package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	pgdb "github.com/jishengkele/naxia/db"
)

// egressChain is the dedicated iptables chain holding the force-proxy allowlist.
// Keeping it separate from OUTPUT means enabling/disabling the policy never
// disturbs rules the operator or the platform put there themselves, and cleanup
// is a single chain flush.
const egressChain = "NAXIA_EGRESS"

// egressRule is one allowlisted destination rendered into the chain.
type egressRule struct {
	Note  string `json:"note"`            // human readable, e.g. "落地代理"
	Dest  string `json:"dest"`            // CIDR or literal IP
	Proto string `json:"proto,omitempty"` // "tcp" / "udp" / "" = any
	Port  string `json:"port,omitempty"`  // literal port or "" = any
}

// EgressFirewall enforces "force_proxy" at the NETWORK layer.
//
// 为什么必须有这一层：force_proxy 原本只是给子进程注入 HTTP_PROXY/… 环境变量，
// 任何自己开 socket 的东西（nmap、脚本里的 socket、WebFetch 的直连重试）都能绕过去，
// 流量仍旧从本机 IP 出去——生产环境正是因此吃了机房 Abuse 投诉。
// 这里在容器内装一条 OUTPUT 前置链：只放行回环、已建立连接、数据库、落地代理、
// LLM 端点和 DNS 解析器，其余一律 REJECT。于是"没走代理"不再是泄漏，而是直接连不上。
type EgressFirewall struct {
	mu      sync.Mutex
	applied bool
	rules   []egressRule
	lastErr string
}

func newEgressFirewall() *EgressFirewall { return &EgressFirewall{} }

// Applied reports whether the allowlist chain is currently installed.
func (f *EgressFirewall) Applied() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.applied
}

// LastError returns the most recent apply failure (empty when healthy).
func (f *EgressFirewall) LastError() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastErr
}

// Rules returns a copy of the installed allowlist.
func (f *EgressFirewall) Rules() []egressRule {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]egressRule(nil), f.rules...)
}

// Apply (re)installs the chain: flush, add one RETURN per allowlist entry, then a
// final REJECT, and make sure OUTPUT jumps here first. Idempotent — re-running it
// just rebuilds the rule set in place.
func (f *EgressFirewall) Apply(rules []egressRule) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if _, err := lookPath("iptables"); err != nil {
		f.applied = false
		f.lastErr = "容器内没有 iptables（镜像需安装 iptables，且容器需要 NET_ADMIN 权限）"
		return fmt.Errorf("%s", f.lastErr)
	}
	if err := installChain("iptables", rules); err != nil {
		f.applied = false
		f.lastErr = err.Error()
		return err
	}
	// IPv6: best effort. Compose 默认 bridge 没有 v6，装不上不影响主流程。
	if _, err := lookPath("ip6tables"); err == nil {
		if err := installChain("ip6tables", rules); err != nil {
			log.Printf("[egress] IPv6 规则下发失败（不影响 IPv4 强制）: %v", err)
		}
	}
	f.applied = true
	f.rules = append([]egressRule(nil), rules...)
	f.lastErr = ""
	return nil
}

// Clear removes the jump and the chain, restoring unrestricted egress.
func (f *EgressFirewall) Clear() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	uninstallChain("iptables")
	if _, err := lookPath("ip6tables"); err == nil {
		uninstallChain("ip6tables")
	}
	f.applied = false
	f.rules = nil
	f.lastErr = ""
	return nil
}

// Snapshot returns the live chain contents (iptables -S) for diagnostics.
func (f *EgressFirewall) Snapshot() string {
	out, err := runCmd("iptables", "-S", egressChain)
	if err != nil {
		return strings.TrimSpace(string(out))
	}
	return strings.TrimSpace(string(out))
}

func installChain(bin string, rules []egressRule) error {
	wantV6 := bin == "ip6tables"
	// 链不存在则创建；已存在时报错，忽略即可。
	if _, err := runCmd(bin, "-N", egressChain); err != nil {
		if !strings.Contains(strings.ToLower(err.Error()), "exist") {
			// 老版本 iptables 的提示文案不统一，只要能继续 Flush 就继续。
		}
	}
	if _, err := runCmd(bin, "-F", egressChain); err != nil {
		return fmt.Errorf("清空 %s 链失败: %v", egressChain, err)
	}
	add := func(args ...string) error {
		full := append([]string{"-A", egressChain}, args...)
		if _, err := runCmd(bin, full...); err != nil {
			return fmt.Errorf("%s %s 失败: %v", bin, strings.Join(full, " "), err)
		}
		return nil
	}
	// 回环与已建立连接必须放行，否则容器自己的 localhost 通信（MITM、dnsmasq）也会断。
	if err := add("-o", "lo", "-j", "RETURN"); err != nil {
		return err
	}
	if err := add("-m", "conntrack", "--ctstate", "ESTABLISHED,RELATED", "-j", "RETURN"); err != nil {
		return err
	}
	for _, r := range rules {
		// 地址族必须匹配：iptables 只接受 IPv4，ip6tables 只接受 IPv6。
		// 混着装会让整条链下发失败——而 Apply 失败等于 applied=false，
		// 任务会被拒绝启动。曾经因为白名单里解析出一个 AAAA 记录就炸掉整个
		// 强制策略，所以这里必须按族过滤，而不是依赖 iptables 报错。
		if r.Dest != "" && isIPv6Addr(r.Dest) != wantV6 {
			continue
		}
		args := make([]string, 0, 8)
		if r.Dest != "" {
			args = append(args, "-d", r.Dest)
		}
		if r.Proto != "" {
			args = append(args, "-p", r.Proto)
		}
		if r.Port != "" {
			args = append(args, "--dport", r.Port)
		}
		args = append(args, "-j", "RETURN")
		if err := add(args...); err != nil {
			return err
		}
	}
	// 兜底拒绝：用 REJECT 而不是 DROP，让工具立刻拿到"连不上"而不是卡到超时。
	// reject 类型分地址族：IPv6 不认 icmp-port-unreachable，要用 icmp6-port-unreachable，
	// 否则 ip6tables 每次下发都会报 unknown reject type（行为正确但日志噪音很大）。
	rejectWith := "icmp-port-unreachable"
	if wantV6 {
		rejectWith = "icmp6-port-unreachable"
	}
	if err := add("-j", "REJECT", "--reject-with", rejectWith); err != nil {
		return err
	}
	// 挂到 OUTPUT 最前面（幂等：已挂就不重复插）。
	if _, err := runCmd(bin, "-C", "OUTPUT", "-j", egressChain); err != nil {
		if _, err := runCmd(bin, "-I", "OUTPUT", "1", "-j", egressChain); err != nil {
			return fmt.Errorf("%s 挂载 OUTPUT 失败（容器可能缺少 NET_ADMIN）: %v", bin, err)
		}
	}
	return nil
}

func uninstallChain(bin string) {
	for i := 0; i < 8; i++ {
		if _, err := runCmd(bin, "-D", "OUTPUT", "-j", egressChain); err != nil {
			break
		}
	}
	if _, err := runCmd(bin, "-F", egressChain); err == nil {
		_, _ = runCmd(bin, "-X", egressChain)
	}
}

// isIPv6Addr reports whether dest is an IPv6 literal (contains a colon).
// Used to keep iptables and ip6tables rule sets from contaminating each other.
func isIPv6Addr(dest string) bool { return strings.Contains(dest, ":") }

// lookPath / runCmd are variables so tests can stub out the real binaries.
var lookPath = exec.LookPath

var runCmd = func(bin string, args ...string) ([]byte, error) {
	out, err := exec.Command(bin, args...).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			return out, err
		}
		return out, fmt.Errorf("%v: %s", err, msg)
	}
	return out, nil
}

// --- allowlist derivation -------------------------------------------------

// egressAllowlist derives every destination that must stay reachable while the
// force-proxy firewall is up. Everything not listed here becomes unreachable, so
// this list is deliberately minimal: the landing proxy, the database, the LLM
// endpoints, and the DNS resolvers the MITM needs to resolve target names.
func (m *Manager) egressAllowlist() []egressRule {
	var rules []egressRule
	add := func(note, dest, proto, port string) {
		dest = strings.TrimSpace(dest)
		if dest == "" {
			return
		}
		rules = append(rules, egressRule{Note: note, Dest: dest, Proto: proto, Port: port})
	}

	// 1) 落地代理：整个强制模式的核心出口。主机名先解析成 IP 再放行，
	//    避免规则里出现域名（iptables 每次请求都会重新解析，慢且不可控）。
	//
	//    多落地：启用中的落地全部放行进白名单。只放"当前被选中那一条"会在
	//    故障转移的瞬间把流量送进 REJECT——选路发生在应用层，防火墙必须先
	//    把所有候选都打开，否则切换等于断网。
	m.landingAllowlistRules(add)
	// 全局代理池：全部候选一起放行，故障转移的瞬间才不会撞上 REJECT。
	proxies := m.GlobalProxies()
	if len(proxies) == 0 {
		if raw := m.GlobalProxy(); raw != "" {
			proxies = []string{raw}
		}
	}
	for _, raw := range proxies {
		for _, r := range proxyRules(raw, "落地代理") {
			add(r.Note, r.Dest, r.Proto, r.Port)
		}
	}

	// 2) 数据库（容器内是 compose 服务名，解析成 IP）。不放行这个应用自己就起不来。
	if dsn, _, err := pgdb.DSN(); err == nil {
		if u, err := url.Parse(dsn); err == nil && u.Hostname() != "" {
			port := u.Port()
			if port == "" {
				port = "5432"
			}
			for _, ip := range resolveHostIPs(u.Hostname()) {
				add("PostgreSQL", ip, "tcp", port)
			}
		}
	}

	// 3) LLM 端点：这不是目标流量，但掐掉它 agent 就完全不能思考，任务形同瘫痪。
	//    注意：profile 自带 proxy 时，实际连的是那个代理而不是 base_url，所以放行的
	//    必须是代理地址，否则配上 LLM 代理反而连不上。
	for _, e := range m.llmEndpoints() {
		for _, ip := range resolveHostIPs(e.host) {
			add(e.note, ip, "tcp", e.port)
		}
	}

	// 4) 联网搜索后端 / 更新下载用的独立代理：同样属于基础设施流量。
	if _, wsProxy, _, _ := m.WebSearchSettings(); wsProxy != "" {
		if u, err := url.Parse(wsProxy); err == nil && u.Hostname() != "" {
			port := u.Port()
			if port == "" {
				port = defaultSchemePort(u.Scheme)
			}
			for _, ip := range resolveHostIPs(u.Hostname()) {
				add("搜索代理", ip, "tcp", port)
			}
		}
	}
	if raw := m.updateProxySetting(); raw != "" {
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
			port := u.Port()
			if port == "" {
				port = defaultSchemePort(u.Scheme)
			}
			for _, ip := range resolveHostIPs(u.Hostname()) {
				add("更新代理", ip, "tcp", port)
			}
		}
	}

	// 5) DNS 解析器：MITM 要解析目标域名才能重签证书。只放行系统配置的解析器，
	//    不是"随便哪个 DNS 都能出"。
	for _, ns := range dnsResolvers() {
		add("DNS", ns, "udp", "53")
		add("DNS", ns, "tcp", "53")
	}

	return dedupeRules(rules)
}

type llmEndpoint struct{ host, port, note string }

// llmEndpoints collects the destination each configured LLM profile actually
// dials: the profile's own proxy when it has one, otherwise its base_url host.
func (m *Manager) llmEndpoints() []llmEndpoint {
	if m.pg == nil {
		return nil
	}
	profiles, err := m.pg.ListProfiles()
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []llmEndpoint
	for _, p := range profiles {
		if p == nil {
			continue
		}
		target := strings.TrimSpace(p.BaseURL)
		note := "LLM"
		if px := strings.TrimSpace(p.Proxy); px != "" {
			target = px
			note = "LLM代理"
		}
		if target == "" {
			continue
		}
		u, err := url.Parse(target)
		if err != nil || u.Hostname() == "" {
			continue
		}
		port := u.Port()
		if port == "" {
			port = defaultSchemePort(u.Scheme)
		}
		key := u.Hostname() + ":" + port
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, llmEndpoint{host: u.Hostname(), port: port, note: note})
	}
	return out
}

// updateProxySetting returns the dedicated proxy the self-updater uses
// (settings key update.network). Empty when it is not configured or unparsable.
func (m *Manager) updateProxySetting() string {
	if m == nil || m.pg == nil {
		return ""
	}
	raw, ok, err := m.pg.GetSetting(updateSettingsKey)
	if err != nil || !ok {
		return ""
	}
	var cfg struct {
		Proxy string `json:"proxy"`
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return ""
	}
	return strings.TrimSpace(cfg.Proxy)
}

// proxyRules 把一条代理地址展开成放行规则：主机名先解析成 IP，端口缺省按 scheme 补。
// 保存前的"测试"也要用它——候选地址不在白名单里时，容器连出去会被自己的
// REJECT 挡掉，表现为 connection refused，看起来像节点挂了。
func proxyRules(raw, note string) []egressRule {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return nil
	}
	port := u.Port()
	if port == "" {
		port = defaultSchemePort(u.Scheme)
	}
	var out []egressRule
	for _, ip := range resolveHostIPs(u.Hostname()) {
		out = append(out, egressRule{Note: note, Dest: ip, Proto: "tcp", Port: port})
	}
	return out
}

func defaultSchemePort(scheme string) string {
	switch strings.ToLower(scheme) {
	case "http", "socks5", "socks5h", "socks4":
		return "80"
	default:
		return "443"
	}
}

// resolveHostIPs returns the IPs for host (or host itself when it already is an
// IP). Resolution failures yield an empty list: the allowlist then simply omits
// that entry, and the connection is rejected — fail closed, never silently open.
func resolveHostIPs(host string) []string {
	if ip := net.ParseIP(host); ip != nil {
		return []string{ip.String()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupHost(ctx, host)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if ip := net.ParseIP(a); ip != nil {
			out = append(out, ip.String())
		}
	}
	sort.Strings(out)
	return out
}

// dnsResolvers parses /etc/resolv.conf for nameserver entries.
func dnsResolvers() []string {
	b, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && strings.EqualFold(f[0], "nameserver") {
			if ip := net.ParseIP(f[1]); ip != nil {
				out = append(out, ip.String())
			}
		}
	}
	return out
}

func dedupeRules(in []egressRule) []egressRule {
	seen := map[string]bool{}
	out := make([]egressRule, 0, len(in))
	for _, r := range in {
		key := r.Dest + "|" + r.Proto + "|" + r.Port
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, r)
	}
	return out
}

// applyEgressPolicy reconciles the firewall with the current egress settings.
// Called at startup and after every egress-related settings change.
// withTemporaryEgress 在回调期间把一条候选代理临时加进白名单，回调结束后恢复。
// 用于"保存前测试"：候选地址还没进白名单时，容器出站会被自己的 REJECT 挡掉，
// 测出来是 connection refused，既误导操作者，也没法判断节点本身是否健康。
func (m *Manager) withTemporaryEgress(raw string, fn func()) {
	if m == nil || m.egressFw == nil || !m.ForceProxyOnly() || strings.TrimSpace(raw) == "" {
		fn()
		return
	}
	extra := proxyRules(raw, "候选代理(测试)")
	if len(extra) == 0 {
		fn()
		return
	}
	rules := dedupeRules(append(m.egressAllowlist(), extra...))
	if err := m.egressFw.Apply(rules); err != nil {
		log.Printf("[egress] 临时放行候选代理失败，按原策略测试: %v", err)
		fn()
		return
	}
	defer m.applyEgressPolicy()
	fn()
}

func (m *Manager) applyEgressPolicy() {
	if m.egressFw == nil {
		return
	}
	if m.EgressMode() != "force_proxy" {
		if m.egressFw.Applied() {
			if err := m.egressFw.Clear(); err != nil {
				log.Printf("[egress] 撤销出站白名单失败: %v", err)
			} else {
				log.Printf("[egress] 已退出强制代理模式，出站限制已撤销")
			}
		}
		return
	}
	rules := m.egressAllowlist()
	if err := m.egressFw.Apply(rules); err != nil {
		log.Printf("[egress] 强制代理的出站白名单下发失败，任务将被拒绝启动: %v", err)
		return
	}
	notes := make([]string, 0, len(rules))
	for _, r := range rules {
		notes = append(notes, r.Note+" "+r.Dest+":"+r.Port)
	}
	log.Printf("[egress] 强制代理已生效：仅放行 %d 条目的地，其余出站一律拒绝（%s）", len(rules), strings.Join(notes, ", "))
}

// EgressEnforced reports whether the force-proxy policy is actually enforced at
// the network layer. Task admission refuses to start anything while this is
// false, so a misconfigured container can never silently leak the host IP.
func (m *Manager) EgressEnforced() (bool, string) {
	if m == nil || m.egressFw == nil {
		return false, "出站防火墙未初始化"
	}
	if m.egressFw.Applied() {
		return true, ""
	}
	if msg := m.egressFw.LastError(); msg != "" {
		return false, msg
	}
	return false, "出站白名单尚未下发"
}
