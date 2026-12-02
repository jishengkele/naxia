package server

import (
	"strings"
	"testing"
)

// The built-in templates carry long prose after the fill-in zone. Those paragraphs
// contain example URLs (api.ipify.org for the egress check, dns.google for DoH),
// and parsing the whole description made the FIRST one look like the task's target.
func TestTargetZoneOnlyReturnsFillInArea(t *testing.T) {
	desc := strings.Join([]string{
		"━━━━━━━━━━ 填写区（创建任务时替换，其余内容不要动）━━━━━━━━━━",
		"66.96.222.0/24",
		"101.100.187.0/24",
		"━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━",
		"",
		"L1 直接关联（免批准，可直接测）",
		"  · 候选节点的出口 IP：用 curl -x <候选> https://api.ipify.org 取回的 IP。",
		"  · DNS 查询一律用 DoH：curl " + "https://dns.google/resolve?name=NAME",
	}, "\n")

	got := targetZone(desc)
	want := "66.96.222.0/24\n101.100.187.0/24"
	if got != want {
		t.Fatalf("targetZone() = %q, want %q", got, want)
	}
	if strings.Contains(got, "api.ipify.org") || strings.Contains(got, "dns.google") {
		t.Fatalf("targetZone() leaked template example URLs: %q", got)
	}
}

func TestTargetZoneSingleIP(t *testing.T) {
	desc := "━━━ 填写区 ━━━\nhttps://app.example.com/login\n━━━ 结束 ━━━\n其余说明 https://api.ipify.org"
	got := targetZone(desc)
	if got != "https://app.example.com/login" {
		t.Fatalf("targetZone() = %q", got)
	}
}

func TestTargetZoneFallsBackToFirstLine(t *testing.T) {
	// Free-form description (spawn_task payloads, older records): no delimiter at
	// all. The first non-empty line is still the right guess.
	desc := "\n\n   https://target.example.net  \n备注：只测登录页 https://api.ipify.org\n"
	if got := targetZone(desc); got != "https://target.example.net" {
		t.Fatalf("targetZone() = %q", got)
	}
}

// TestSeedScopeIsSkippedBeforeHostParsing pins the ordering inside seed(): a bare
// CIDR can still look like an IP to parseTarget (it matches the leading address), so
// the scope check has to run before any asset is written. What must never happen is
// a /24 being registered as a single "target site".
func TestSeedScopeIsSkippedBeforeHostParsing(t *testing.T) {
	desc := strings.Join([]string{
		"━━━ 填写区 ━━━",
		"10.20.30.0/24",
		"━━━ 结束 ━━━",
		"验证：curl -x socks5h://IP:PORT https://api.ipify.org",
	}, "\n")
	zone := targetZone(desc)
	if strings.Contains(zone, "api.ipify.org") {
		t.Fatalf("targetZone() leaked a template example URL: %q", zone)
	}
	if !looksLikeCIDR(zone) {
		t.Fatal("looksLikeCIDR() must treat the fill-in zone as a scope so seed() skips it")
	}
}

func TestLooksLikeCIDR(t *testing.T) {
	yes := []string{
		"66.96.222.0/24",
		"66.96.222.0/24\n101.100.187.0/24",
		"45.12.0.0-45.12.3.255",
	}
	for _, s := range yes {
		if !looksLikeCIDR(s) {
			t.Errorf("looksLikeCIDR(%q) = false, want true", s)
		}
	}
	no := []string{
		"https://app.example.com",
		"app.example.com",
		"10.1.2.3",
		"https://10.1.2.3:8443/admin",
	}
	for _, s := range no {
		if looksLikeCIDR(s) {
			t.Errorf("looksLikeCIDR(%q) = true, want false", s)
		}
	}
}
