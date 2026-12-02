package enrich

// doh.go —— 目标域名解析走 DoH（DNS over HTTPS），不走裸 UDP/TCP 53。
//
// 为什么必须这样：容器的 /etc/resolv.conf 指向 Docker 内嵌 DNS（127.0.0.11），
// 它再转发到宿主机的 systemd-resolved（127.0.0.53），最后才到上游 1.1.1.1/8.8.8.8。
// 也就是说，只要在容器里做一次普通的域名解析，这个查询的源地址就是**宿主机公网 IP**。
// 对于渗透任务这是实打实的泄漏：目标域的权威 DNS（以及链路上的被动 DNS 传感器）
// 能直接看到「某 IP 查询了 xxx.target.com」，等于把操作者的真实出口暴露给目标。
//
// DoH 把 DNS 查询包进 HTTPS 请求体，而 HTTPS 请求同样受强制代理约束（egress 白名单
// 只放行落地代理），因此查询与响应都从落地 IP 出去，目标只能看到落地节点。
//
// 这里自己实现而不是用 dnsx 的原因：dnsx 的 Proxy 参数在构造时固定，而平台的出口
// 代理是运行时可切换的（落地增删、捕获开关、模式切换）。自建 client 可以让
// http.Transport.Proxy 每次请求都重新取值，配置改动立即生效。

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// dohEndpoints 是 DoH 解析器列表（RFC 8484 JSON API）。用两家独立服务互为备份：
// 单家故障不应让资产富化整体停摆。都不走裸 UDP，所以不存在"换了解析器仍然泄漏"。
var dohEndpoints = []string{
	"https://dns.google/resolve",
	"https://cloudflare-dns.com/dns-query",
}

// dohResolver 是一个极小的 DoH 客户端，只覆盖本包需要的 A/AAAA/CNAME 查询。
type dohResolver struct {
	client   *http.Client
	endpoint []string
	mu       sync.Mutex
	rr       int // round-robin 游标，避免所有查询都压在同一家
}

// newDoHResolver 构造解析器。proxy 每次请求都会重新求值（nil = 直连），
// 这样切换落地/开关捕获后无需重建引擎。
func newDoHResolver(proxy func() string) *dohResolver {
	tr := &http.Transport{
		// DoH 端点多为自签/中间人环境下的公网服务，这里只做传输，不校验证书链。
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
		DisableKeepAlives:   true,
		TLSHandshakeTimeout: 8 * time.Second,
	}
	if proxy != nil {
		tr.Proxy = func(*http.Request) (*url.URL, error) {
			p := strings.TrimSpace(proxy())
			if p == "" {
				return nil, nil // 直连
			}
			return url.Parse(p)
		}
	}
	return &dohResolver{
		client:   &http.Client{Transport: tr, Timeout: 10 * time.Second},
		endpoint: append([]string(nil), dohEndpoints...),
	}
}

// dohAnswer 是 RFC 8484 JSON 响应里我们关心的字段。
type dohAnswer struct {
	Status int `json:"Status"`
	Answer []struct {
		Name string `json:"name"`
		Type int    `json:"type"`
		TTL  int    `json:"TTL"`
		Data string `json:"data"`
	} `json:"Answer"`
}

// dnsRecordTypes：A=1、CNAME=5、AAAA=28。
const (
	dohTypeA     = 1
	dohTypeCNAME = 5
	dohTypeAAAA  = 28
)

// lookup 查询单个域名，返回按类型分组的记录值。
// 任意一家端点成功即返回；全部失败才返回错误。错误里只带状态码，不带查询内容。
func (r *dohResolver) lookup(ctx context.Context, name string, qtype int) ([]string, error) {
	if r == nil || len(r.endpoint) == 0 {
		return nil, fmt.Errorf("DoH 解析器未初始化")
	}
	r.mu.Lock()
	start := r.rr
	r.rr++
	r.mu.Unlock()

	var lastErr error
	for i := 0; i < len(r.endpoint); i++ {
		ep := r.endpoint[(start+i)%len(r.endpoint)]
		vals, err := r.queryOne(ctx, ep, name, qtype)
		if err == nil {
			return vals, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func (r *dohResolver) queryOne(ctx context.Context, endpoint, name string, qtype int) ([]string, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("name", name)
	q.Set("type", fmt.Sprint(qtype))
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/dns-json")
	req.Header.Set("User-Agent", "naxia-enrich/1.0")

	resp, err := r.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("DoH %s 返回 HTTP %d", u.Host, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return nil, err
	}
	var ans dohAnswer
	if err := json.Unmarshal(body, &ans); err != nil {
		return nil, err
	}
	if ans.Status != 0 {
		// NXDOMAIN(3) / SERVFAIL(2) 都是"没有答案"，当作空结果而不是错误，
		// 否则一个不存在的子域就会把整轮解析标成失败。
		return nil, nil
	}
	out := make([]string, 0, len(ans.Answer))
	for _, a := range ans.Answer {
		if a.Type != qtype {
			continue
		}
		if d := strings.TrimSpace(a.Data); d != "" {
			out = append(out, strings.TrimSuffix(d, "."))
		}
	}
	return out, nil
}

// queryAll 一次性拿到 A / AAAA / CNAME，与原来 dnsx.QueryMultiple 的语义对齐。
func (r *dohResolver) queryAll(ctx context.Context, name string) (a, aaaa, cname []string, err error) {
	type res struct {
		vals []string
		err  error
	}
	var (
		ra, rb, rc res
		wg         sync.WaitGroup
	)
	wg.Add(3)
	go func() { defer wg.Done(); ra.vals, ra.err = r.lookup(ctx, name, dohTypeA) }()
	go func() { defer wg.Done(); rb.vals, rb.err = r.lookup(ctx, name, dohTypeAAAA) }()
	go func() { defer wg.Done(); rc.vals, rc.err = r.lookup(ctx, name, dohTypeCNAME) }()
	wg.Wait()
	if ra.err != nil && rb.err != nil && rc.err != nil {
		return nil, nil, nil, ra.err
	}
	return ra.vals, rb.vals, rc.vals, nil
}


