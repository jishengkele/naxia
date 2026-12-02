package server

// landings.go —— 多落地的运行态：选路、健康探测、与强制代理白名单的联动。
//
// 旧的模型只有一个 settings.global_proxy，全局共用。问题是：
//   * 单点故障：这条代理挂掉，整个平台的外网能力同时消失（watchdog 只能把
//     所有任务停掉）；
//   * 用途不匹配：扫描类的重流量和 LLM 调用从同一个 IP 出去，前者容易把 IP
//     打黑，连带把模型调用一起掐死；
//   * 出口不透明：一条代理对应一个出口 IP，出问题时无法判断是"代理挂了"还是
//     "目标把我们的出口封了"。
//
// 现在把"落地"提为一等对象：landings 存配置，landing_routes 存用途绑定，
// selectLanding(purpose) 按 priority 顺序挑一条健康的、用途匹配的出口。若该
// 用途没有专用绑定，回落到 general；再没有就回落到旧字段 global_proxy，
// 保证老部署升级后行为不变。

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	pgdb "github.com/jishengkele/naxia/db"
	"github.com/jishengkele/naxia/traffic"
)

// landingProbeURL 用来问"我现在的出口 IP 是多少"。与 watchdog 用同一个端点，
// 但这里要解析出 IP，所以用它返回 JSON 的形式。
const landingProbeURL = "https://api.ipify.org?format=json"

// landingProbeTimeout 是单条落地的探测超时。落地常常在境外，给足 12 秒。
var landingProbeTimeout = 12 * time.Second

// LandingView 是给前端的一条落地视图：配置 + 运行态 + 归属用途。
type LandingView struct {
	*pgdb.Landing
	// Purposes 直接复用落地自带的标签；额外给出该落地被哪些用途绑定（含显式
	// 绑定的 priority），让"这条落地具体给什么使用"在界面上一次看全。
	Routes []LandingRouteView `json:"routes"`
	// SelectedFor 列出当前会选中这条落地的用途（按顺序第一条命中）。
	SelectedFor []string `json:"selected_for"`
}

// LandingRouteView 是一条用途绑定的展示形态。
type LandingRouteView struct {
	Purpose   string `json:"purpose"`
	Priority  int    `json:"priority"`
	Enabled   bool   `json:"enabled"`
	PurposeCN string `json:"purpose_cn"`
}

// landingsMu 保护下面两个缓存字段。选路在每次出站时都会被读到，因此走读锁；
// 刷新由设置变更与探测回调触发，走写锁。
type landingState struct {
	landings []*pgdb.Landing
	routes   []*pgdb.LandingRoute
	loadedAt time.Time
}

var landingCacheMu sync.RWMutex
var landingCache = landingState{}

// LoadLandings 从库里重读落地与绑定，刷新进程内缓存。任何落地配置变更后必须
// 调用它，否则选路还在用旧快照。
//
// 除了缓存，这里还必须同步 MITM 的上游：流量捕获开启时，Agent 拿到的代理地址是
// 本地录制代理 127.0.0.1:8788，真正出网的是"MITM 的上游"。上游若只在启动时按
// global_proxy 设一次，之后新增/切换落地都不会生效——探测显示落地健康、界面也
// 标着"正在生效"，实际流量却仍从 global_proxy 甚至直连出去。放在这里统一刷新，
// 创建/修改/删除/绑定/探测五条路径都覆盖到。
func (m *Manager) LoadLandings() error {
	if m == nil || m.pg == nil {
		return nil
	}
	landings, err := m.pg.ListLandings()
	if err != nil {
		return err
	}
	routes, err := m.pg.ListLandingRoutes()
	if err != nil {
		return err
	}
	landingCacheMu.Lock()
	landingCache = landingState{landings: landings, routes: routes, loadedAt: time.Now()}
	landingCacheMu.Unlock()
	m.syncTrafficUpstream()
	return nil
}

// syncTrafficUpstream points the recording MITM at whatever proxy agents would use
// for general target traffic (landing first, global_proxy as fallback, empty when
// the policy is direct). Safe to call when capture is off or traffic is disabled.
func (m *Manager) syncTrafficUpstream() {
	if m == nil || m.traffic == nil {
		return
	}
	upstream := m.EffectiveProxy(pgdb.PurposeGeneral)
	if err := m.traffic.SetUpstreamProxy(upstream); err != nil {
		log.Printf("[proxy] 录制代理上游 %q 无效，已忽略: %v", upstream, err)
	}
}

// landingsSnapshot 返回缓存快照（浅拷贝切片头即可，元素不再修改）。
func landingsSnapshot() ([]*pgdb.Landing, []*pgdb.LandingRoute) {
	landingCacheMu.RLock()
	defer landingCacheMu.RUnlock()
	return landingCache.landings, landingCache.routes
}

// selectLanding 按用途挑一条可用落地。
//
// 选择顺序（第一个命中即返回）：
//  1. 该用途的绑定，按 priority 升序，跳过 disabled；
//  2. 若该用途是 general 以外且没有可用绑定 → 回落到 general 的绑定；
//  3. 还没命中 → 返回 nil，调用方回落到旧字段 global_proxy。
//
// 跳过条件：落地被停用、健康探测失败。healthy 为 false 且从未探测过
// （last_probe_at 为空）时也跳过——宁可回落到 general，也不把流量送给一个
// 从未验证过的地址。
func selectLanding(purpose string) *pgdb.Landing {
	landings, routes := landingsSnapshot()
	if len(landings) == 0 {
		return nil
	}
	byID := make(map[int64]*pgdb.Landing, len(landings))
	for _, l := range landings {
		if l != nil && l.Enabled && l.Healthy {
			byID[l.ID] = l
		}
	}
	if len(byID) == 0 {
		return nil
	}

	pick := func(target string) *pgdb.Landing {
		type cand struct {
			l  *pgdb.Landing
			pr int
		}
		var cands []cand
		for _, r := range routes {
			if r == nil || !r.Enabled || r.Purpose != target {
				continue
			}
			if l := byID[r.LandingID]; l != nil {
				cands = append(cands, cand{l: l, pr: r.Priority})
			}
		}
		sort.SliceStable(cands, func(i, j int) bool {
			if cands[i].pr != cands[j].pr {
				return cands[i].pr < cands[j].pr
			}
			return cands[i].l.ID < cands[j].l.ID
		})
		if len(cands) > 0 {
			return cands[0].l
		}
		return nil
	}

	if l := pick(purpose); l != nil {
		return l
	}
	if purpose != pgdb.PurposeGeneral {
		if l := pick(pgdb.PurposeGeneral); l != nil {
			return l
		}
	}
	return nil
}

// ProxyForPurpose 返回某个用途当前应使用的代理地址。
//
// 返回空字符串表示"没有专用落地"——调用方应回落到 GlobalProxy()。这样老部署
// （只配了 global_proxy、没有 landings）的行为与升级前完全一致。
func (m *Manager) ProxyForPurpose(purpose string) string {
	if l := selectLanding(purpose); l != nil {
		return l.ProxyURL
	}
	return ""
}

// EffectiveProxy 返回某个用途真正会用的代理：专用落地优先，否则全局代理。
// 这是所有出站路径唯一应该调用的入口。
func (m *Manager) EffectiveProxy(purpose string) string {
	if m == nil {
		return ""
	}
	if px := m.ProxyForPurpose(purpose); px != "" {
		return px
	}
	if m.EgressMode() == "direct" {
		return ""
	}
	return m.GlobalProxy()
}

// LandingsView 组装前端需要的落地列表：配置 + 绑定 + 当前选中的用途。
func (m *Manager) LandingsView() []LandingView {
	landings, routes := landingsSnapshot()
	routeByLanding := make(map[int64][]LandingRouteView)
	for _, r := range routes {
		if r == nil {
			continue
		}
		cn := pgdb.LandingPurposeLabels[r.Purpose]
		if cn == "" {
			cn = r.Purpose
		}
		routeByLanding[r.LandingID] = append(routeByLanding[r.LandingID], LandingRouteView{
			Purpose: r.Purpose, Priority: r.Priority, Enabled: r.Enabled, PurposeCN: cn,
		})
	}
	out := make([]LandingView, 0, len(landings))
	for _, l := range landings {
		if l == nil {
			continue
		}
		// 必须给空切片而不是 nil：nil 切片会被 encoding/json 序列化成 null，
		// 前端对 routes 直接 .some() 会抛 TypeError，整个设置页白屏。
		rv := routeByLanding[l.ID]
		if rv == nil {
			rv = []LandingRouteView{}
		}
		sort.SliceStable(rv, func(i, j int) bool {
			if rv[i].Priority != rv[j].Priority {
				return rv[i].Priority < rv[j].Priority
			}
			return rv[i].Purpose < rv[j].Purpose
		})
		// 当前实际会选中它的用途（用于在界面标出"正在生效"）。
		// 同上：空值也要序列化成 []，前端会读 .length。
		selected := make([]string, 0, len(landingPurposes()))
		for _, p := range landingPurposes() {
			if picked := selectLanding(p); picked != nil && picked.ID == l.ID {
				selected = append(selected, p)
			}
		}
		out = append(out, LandingView{Landing: l, Routes: rv, SelectedFor: selected})
	}
	return out
}

// landingPurposes 返回全部用途 key，顺序稳定（前端展示顺序）。
func landingPurposes() []string {
	out := make([]string, 0, len(pgdb.LandingPurposeLabels))
	for p := range pgdb.LandingPurposeLabels {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// probeLanding 实测一条落地：经它请求 landingProbeURL，解析出口 IP。
// 返回 (出口IP, 延迟毫秒, 错误)。错误非空表示这条落地当前不可用。
func probeLanding(ctx context.Context, proxyRaw string) (string, int, error) {
	u, err := traffic.ValidateProxyURL(proxyRaw)
	if err != nil {
		return "", 0, err
	}
	tr := &http.Transport{
		Proxy: http.ProxyURL(u),
		// 落地可能是自签证书的私有代理，探测只看"能不能出去"，不校验链。
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
		DisableKeepAlives: true,
	}
	client := &http.Client{
		Transport: tr,
		Timeout:   landingProbeTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, landingProbeURL, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("User-Agent", "naxia-landing-probe/1.0")
	resp, err := client.Do(req)
	latency := int(time.Since(start).Milliseconds())
	if err != nil {
		return "", latency, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if err != nil {
		return "", latency, err
	}
	if resp.StatusCode != http.StatusOK {
		return "", latency, fmt.Errorf("探测端点返回 HTTP %d", resp.StatusCode)
	}
	var v struct {
		IP string `json:"ip"`
	}
	if json.Unmarshal(body, &v) == nil && strings.TrimSpace(v.IP) != "" {
		return strings.TrimSpace(v.IP), latency, nil
	}
	// 少数镜像返回纯文本 IP。
	if s := strings.TrimSpace(string(body)); s != "" && len(s) < 64 {
		return s, latency, nil
	}
	return "", latency, fmt.Errorf("无法从探测响应解析出口 IP（收到 %d 字节）", len(body))
}

// ProbeLanding 探测一条落地并写回结果；返回探测后的视图。
func (m *Manager) ProbeLanding(id int64) (*pgdb.Landing, error) {
	if m == nil || m.pg == nil {
		return nil, fmt.Errorf("数据库不可用")
	}
	l, err := m.pg.GetLanding(id)
	if err != nil {
		return nil, err
	}
	if l == nil {
		return nil, pgdb.ErrLandingNotFound
	}
	ctx, cancel := context.WithTimeout(context.Background(), landingProbeTimeout+3*time.Second)
	defer cancel()
	exitIP, latency, probeErr := probeLanding(ctx, l.ProxyURL)
	msg := ""
	if probeErr != nil {
		msg = probeErr.Error()
	}
	if err := m.pg.RecordLandingProbe(id, exitIP, probeErr == nil, latency, msg); err != nil {
		return nil, err
	}
	if err := m.LoadLandings(); err != nil {
		return nil, err
	}
	// 出口集合可能变了（某条落地从健康变不健康），强制代理的白名单要跟着重算。
	m.applyEgressPolicy()
	return m.pg.GetLanding(id)
}

// ProbeAllLandings 并发探测全部落地的健康（供界面"一键全测"与守护进程使用）。
// 返回每个 id 的探测结果摘要。
func (m *Manager) ProbeAllLandings() map[int64]string {
	landings, _ := landingsSnapshot()
	out := make(map[int64]string, len(landings))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, l := range landings {
		if l == nil {
			continue
		}
		wg.Add(1)
		go func(id int64, proxy string) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), landingProbeTimeout+3*time.Second)
			defer cancel()
			exitIP, latency, err := probeLanding(ctx, proxy)
			msg := exitIP
			if err != nil {
				msg = "失败: " + err.Error()
			} else {
				msg = fmt.Sprintf("%s (%dms)", exitIP, latency)
			}
			_ = m.pg.RecordLandingProbe(id, exitIP, err == nil, latency, boolStr(err != nil, err))
			mu.Lock()
			out[id] = msg
			mu.Unlock()
		}(l.ID, l.ProxyURL)
	}
	wg.Wait()
	if err := m.LoadLandings(); err != nil {
		log.Printf("[landing] 探测后刷新缓存失败: %v", err)
	}
	m.applyEgressPolicy()
	return out
}

// boolStr 在 cond 为真时返回 err 文本，否则空串（避免把 nil 解引用）。
func boolStr(cond bool, err error) string {
	if cond && err != nil {
		return err.Error()
	}
	return ""
}

// landingAllowlistRules 把"所有可能被用到的落地 + 每个用途实际会用的落地"
// 汇成强制代理白名单条目。强制代理模式下出站只放行这些地址，所以必须覆盖
// 每一个可能被选中的落地——漏一条就是"选了它但连不出去"。
func (m *Manager) landingAllowlistRules(add func(note, dest, proto, port string)) {
	landings, _ := landingsSnapshot()
	seen := map[string]bool{}
	addOne := func(note, raw string) {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || u.Hostname() == "" {
			return
		}
		port := u.Port()
		if port == "" {
			port = defaultSchemePort(u.Scheme)
		}
		key := u.Hostname() + ":" + port
		if seen[key] {
			return
		}
		seen[key] = true
		for _, ip := range resolveHostIPs(u.Hostname()) {
			add(note, ip, "tcp", port)
		}
	}
	for _, l := range landings {
		if l == nil || !l.Enabled {
			continue
		}
		addOne("落地 "+l.Name, l.ProxyURL)
	}
}
