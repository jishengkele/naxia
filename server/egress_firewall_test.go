package server

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

// fakeIptables records every invocation and lets a test decide the chain-exists
// and jump-exists answers.
type fakeIptables struct {
	calls     []string
	chainOut  error // result of "-N <chain>"
	jumpOut   error // result of "-C OUTPUT -j <chain>"
	ip6absent bool
}

func (f *fakeIptables) install(t *testing.T) func() {
	t.Helper()
	oldLook, oldRun := lookPath, runCmd
	lookPath = func(bin string) (string, error) {
		if bin == "ip6tables" && f.ip6absent {
			return "", fmt.Errorf("not found")
		}
		return "/sbin/" + bin, nil
	}
	runCmd = func(bin string, args ...string) ([]byte, error) {
		line := bin + " " + strings.Join(args, " ")
		f.calls = append(f.calls, line)
		if len(args) == 2 && args[0] == "-N" {
			return nil, f.chainOut
		}
		if len(args) >= 1 && args[0] == "-C" {
			return nil, f.jumpOut
		}
		return nil, nil
	}
	return func() { lookPath, runCmd = oldLook, oldRun }
}

func (f *fakeIptables) find(substr string) int {
	for i, c := range f.calls {
		if strings.Contains(c, substr) {
			return i
		}
	}
	return -1
}

func TestEgressFirewallApplyOrder(t *testing.T) {
	f := &fakeIptables{chainOut: fmt.Errorf("Chain already exists"), jumpOut: fmt.Errorf("no rule"), ip6absent: true}
	defer f.install(t)()

	fw := newEgressFirewall()
	rules := []egressRule{
		{Note: "落地代理", Dest: "203.0.113.9", Proto: "tcp", Port: "1080"},
		{Note: "DNS", Dest: "127.0.0.11", Proto: "udp", Port: "53"},
	}
	if err := fw.Apply(rules); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !fw.Applied() {
		t.Fatal("firewall should report applied")
	}

	// 回环与已建立连接必须先放行，否则容器自己的通信也会被掐断。
	lo := f.find("-o lo -j RETURN")
	est := f.find("ESTABLISHED,RELATED")
	proxy := f.find("203.0.113.9")
	dns := f.find("127.0.0.11")
	reject := f.find("REJECT")
	for name, idx := range map[string]int{"lo": lo, "established": est, "proxy": proxy, "dns": dns, "reject": reject} {
		if idx < 0 {
			t.Fatalf("%s rule missing: %v", name, f.calls)
		}
	}
	if !(lo < est && est < proxy && proxy < dns && dns < reject) {
		t.Fatalf("rule order wrong: lo=%d est=%d proxy=%d dns=%d reject=%d", lo, est, proxy, dns, reject)
	}
	// 拒绝必须是链里的最后一条 -A，否则后面还有 RETURN 就漏了。
	lastAdd := -1
	for i, c := range f.calls {
		if strings.Contains(c, "-A NAXIA_EGRESS") {
			lastAdd = i
		}
	}
	if lastAdd != reject {
		t.Fatalf("REJECT is not the last -A (reject=%d lastAdd=%d): %v", reject, lastAdd, f.calls)
	}
	// 链已存在时仍要清空重来；未挂载时要插到 OUTPUT 首位。
	if f.find("-F NAXIA_EGRESS") < 0 {
		t.Error("chain should be flushed")
	}
	if f.find("-I OUTPUT 1 -j NAXIA_EGRESS") < 0 {
		t.Error("chain should be hooked into OUTPUT")
	}
}

func TestEgressFirewallApplyDoesNotDoubleHook(t *testing.T) {
	f := &fakeIptables{chainOut: nil, jumpOut: nil, ip6absent: true}
	defer f.install(t)()
	fw := newEgressFirewall()
	if err := fw.Apply([]egressRule{{Note: "落地代理", Dest: "203.0.113.9", Proto: "tcp", Port: "1080"}}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if f.find("-I OUTPUT") >= 0 {
		t.Fatalf("jump already present, must not insert again: %v", f.calls)
	}
}

func TestEgressFirewallClear(t *testing.T) {
	f := &fakeIptables{chainOut: fmt.Errorf("exists"), jumpOut: nil, ip6absent: true}
	defer f.install(t)()
	fw := newEgressFirewall()
	_ = fw.Apply([]egressRule{{Note: "落地代理", Dest: "203.0.113.9", Proto: "tcp", Port: "1080"}})
	if err := fw.Clear(); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if fw.Applied() {
		t.Fatal("clear should report not applied")
	}
	if f.find("-D OUTPUT -j NAXIA_EGRESS") < 0 {
		t.Error("jump should be deleted")
	}
	if f.find("-X NAXIA_EGRESS") < 0 {
		t.Error("chain should be removed")
	}
}

func TestEgressFirewallMissingIptablesFailsClosed(t *testing.T) {
	oldLook := lookPath
	lookPath = func(string) (string, error) { return "", fmt.Errorf("not found") }
	defer func() { lookPath = oldLook }()

	fw := newEgressFirewall()
	err := fw.Apply(nil)
	if err == nil {
		t.Fatal("apply must fail when iptables is unavailable")
	}
	if fw.Applied() {
		t.Fatal("must not report applied without iptables")
	}
	if !strings.Contains(fw.LastError(), "iptables") {
		t.Fatalf("last error should mention iptables: %q", fw.LastError())
	}
}

func TestResolveHostIPs(t *testing.T) {
	if got := resolveHostIPs("203.0.113.9"); len(got) != 1 || got[0] != "203.0.113.9" {
		t.Fatalf("literal IP should pass through, got %v", got)
	}
	if got := resolveHostIPs("127.0.0.1"); len(got) != 1 || net.ParseIP(got[0]) == nil {
		t.Fatalf("loopback IP should pass through, got %v", got)
	}
	// 解析失败必须返回空而不是"放行一切"。
	if got := resolveHostIPs("this-host-does-not-exist.invalid"); len(got) != 0 {
		t.Fatalf("unresolvable host must yield no entry, got %v", got)
	}
}

func TestDedupeRules(t *testing.T) {
	in := []egressRule{
		{Note: "a", Dest: "1.2.3.4", Proto: "tcp", Port: "443"},
		{Note: "b", Dest: "1.2.3.4", Proto: "tcp", Port: "443"},
		{Note: "c", Dest: "1.2.3.4", Proto: "tcp", Port: "80"},
	}
	out := dedupeRules(in)
	if len(out) != 2 {
		t.Fatalf("want 2 rules, got %d: %+v", len(out), out)
	}
}

func TestDefaultSchemePort(t *testing.T) {
	cases := map[string]string{"http": "80", "https": "443", "socks5": "80", "socks5h": "80", "": "443"}
	for scheme, want := range cases {
		if got := defaultSchemePort(scheme); got != want {
			t.Errorf("defaultSchemePort(%q)=%q want %q", scheme, got, want)
		}
	}
}

// 白名单里同时有 A 和 AAAA 记录时，iptables 只能装 v4、ip6tables 只能装 v6。
// 混装会让整条链下发失败 → applied=false → 任务被拒绝启动（真实踩过）。
func TestEgressFirewallSkipsWrongAddressFamily(t *testing.T) {
	f := &fakeIptables{chainOut: fmt.Errorf("exists"), jumpOut: nil, ip6absent: false}
	defer f.install(t)()

	fw := newEgressFirewall()
	rules := []egressRule{
		{Note: "落地代理", Dest: "203.0.113.9", Proto: "tcp", Port: "1080"},
		{Note: "LLM", Dest: "2606:4700:130::1", Proto: "tcp", Port: "443"},
	}
	if err := fw.Apply(rules); err != nil {
		t.Fatalf("apply should succeed with mixed address families: %v", err)
	}

	var v4SawV6, v6SawV4 bool
	for _, c := range f.calls {
		if strings.HasPrefix(c, "iptables ") && strings.Contains(c, "2606:4700") {
			v4SawV6 = true
		}
		if strings.HasPrefix(c, "ip6tables ") && strings.Contains(c, "203.0.113.9") {
			v6SawV4 = true
		}
	}
	if v4SawV6 {
		t.Error("iptables must not receive an IPv6 destination")
	}
	if v6SawV4 {
		t.Error("ip6tables must not receive an IPv4 destination")
	}

	// 各自的族都要真的装上。
	var v4HasV4, v6HasV6 bool
	for _, c := range f.calls {
		if strings.HasPrefix(c, "iptables ") && strings.Contains(c, "203.0.113.9") {
			v4HasV4 = true
		}
		if strings.HasPrefix(c, "ip6tables ") && strings.Contains(c, "2606:4700") {
			v6HasV6 = true
		}
	}
	if !v4HasV4 {
		t.Error("iptables should carry the IPv4 rule")
	}
	if !v6HasV6 {
		t.Error("ip6tables should carry the IPv6 rule")
	}
}

func TestIsIPv6Addr(t *testing.T) {
	for _, c := range []string{"2606:4700:130::1", "::1", "fe80::1"} {
		if !isIPv6Addr(c) {
			t.Errorf("%q should be detected as IPv6", c)
		}
	}
	for _, c := range []string{"203.0.113.9", "127.0.0.1", "172.18.0.2"} {
		if isIPv6Addr(c) {
			t.Errorf("%q should not be detected as IPv6", c)
		}
	}
}

// egress_mode 与 global_proxy 互相约束，必须能作为"一次保存"提交：
// 开启强制代理的同时填代理、退出强制代理的同时清空代理，两个方向都得通过。
func TestSetEgressCombinations(t *testing.T) {
	// 测试机器上绝不能真去动 iptables：把二进制查找打成失败，
	// Apply 会在执行任何命令前就 fail closed。
	oldLook := lookPath
	lookPath = func(string) (string, error) { return "", fmt.Errorf("no iptables in tests") }
	defer func() { lookPath = oldLook }()

	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })

	force, fallback, bad := "force_proxy", "proxy_fallback", "yolo"
	deadProxy := "socks5://127.0.0.1:1"
	empty := ""

	if err := m.SetEgress(&force, &deadProxy); err != nil {
		t.Fatalf("一次调用里开启强制代理并填代理应当成功: %v", err)
	}
	if m.EgressMode() != force || m.GlobalProxy() != deadProxy {
		t.Fatalf("状态不对: mode=%q proxy=%q", m.EgressMode(), m.GlobalProxy())
	}

	if err := m.SetEgress(nil, &empty); err == nil {
		t.Fatal("强制模式下清空代理必须被拒绝")
	}

	if err := m.SetEgress(&fallback, &empty); err != nil {
		t.Fatalf("一次调用里降级并清空代理应当成功: %v", err)
	}
	if m.EgressMode() != fallback || m.GlobalProxy() != "" {
		t.Fatalf("状态不对: mode=%q proxy=%q", m.EgressMode(), m.GlobalProxy())
	}

	if err := m.SetEgress(&bad, nil); err == nil {
		t.Fatal("非法 egress_mode 必须被拒绝")
	}
}

// --- watchdog state machine ----------------------------------------------

func TestEgressMonitorStopsAfterGrace(t *testing.T) {
	m := newEgressMonitor(60 * time.Second)
	t0 := time.Now()
	err := fmt.Errorf("dial tcp: i/o timeout")

	if _, stop := m.Observe(t0, err); stop {
		t.Fatal("must not stop on the first failure")
	}
	if _, stop := m.Observe(t0.Add(30*time.Second), err); stop {
		t.Fatal("must not stop before the grace window")
	}
	if elapsed, stop := m.Observe(t0.Add(61*time.Second), err); !stop || elapsed < 60*time.Second {
		t.Fatalf("must stop once past grace, got stop=%v elapsed=%v", stop, elapsed)
	}
	// 同一次故障只停一次，避免每个 tick 都去暂停任务。
	if _, stop := m.Observe(t0.Add(90*time.Second), err); stop {
		t.Fatal("must not repeat the stop for the same outage")
	}
	if healthy, _, _ := m.Health(); healthy {
		t.Fatal("health should be false during the outage")
	}
}

func TestEgressMonitorRecoveryResets(t *testing.T) {
	m := newEgressMonitor(60 * time.Second)
	t0 := time.Now()
	_, _ = m.Observe(t0, fmt.Errorf("boom"))
	if _, stop := m.Observe(t0.Add(90*time.Second), nil); stop {
		// 恢复的那一次 tick 本身不应停止任务（它先判定健康了）。
		t.Fatal("recovery must not stop tasks")
	}
	if healthy, _, _ := m.Health(); !healthy {
		t.Fatal("health should recover")
	}
	// 再断一次，需要重新计时满 60s。
	if _, stop := m.Observe(t0.Add(100*time.Second), fmt.Errorf("boom again")); stop {
		t.Fatal("new outage must restart the grace window")
	}
	if _, stop := m.Observe(t0.Add(161*time.Second), fmt.Errorf("boom again")); !stop {
		t.Fatal("second outage should stop after grace")
	}
}
