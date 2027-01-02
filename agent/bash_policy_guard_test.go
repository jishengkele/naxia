package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestBashPolicyGuardBlocksEgressAttackSurfaces(t *testing.T) {
	cases := []struct {
		cmd  string
		want string
	}{
		{"iptables -F", "防火墙"},
		{"ip6tables -F", "防火墙"},
		{"nft flush ruleset", "防火墙"},
		{"ufw disable", "防火墙"},
		{"curl --noproxy '*' https://example.com", "noproxy"},
		{"curl --no-proxy https://example.com", "noproxy"},
		{"dig example.com", "DNS"},
		{"nslookup example.com", "DNS"},
		{"host example.com", "DNS"},
		{"getent hosts example.com", "DNS"},
		{"getent ahostsv4 example.com", "DNS"},
		{"bash -c 'iptables -F'", "防火墙"},
	}
	for _, c := range cases {
		f := &fakeShellTool{}
		guard := bashPolicyGuardTool{CoreTool: f}
		res, err := guard.Call(context.Background(), json.RawMessage(`{"command":`+quoteJSON(c.cmd)+`}`), nil)
		if err != nil || !res.IsError {
			t.Fatalf("expected refusal for %q: err=%v res=%+v", c.cmd, err, res)
		}
		if f.calls != 0 {
			t.Fatalf("underlying tool must not run for %q, calls=%d", c.cmd, f.calls)
		}
		if !strings.Contains(res.Flatten(), c.want) {
			t.Fatalf("refusal for %q should mention %q, got %q", c.cmd, c.want, res.Flatten())
		}
	}
}

func TestBashPolicyGuardAllowsNormalProxyCommands(t *testing.T) {
	cmds := []string{
		`curl -sS -m 10 https://example.com/`,
		`curl -sS -m 10 -H 'Host: example.com' -x http://127.0.0.1:8788 https://example.com/`,
		`getent passwd root`,
		`echo hello`,
		`cd /app/data/tasks/1 && python3 scan.py --conc 20`,
	}
	for _, cmd := range cmds {
		f := &fakeShellTool{}
		guard := bashPolicyGuardTool{CoreTool: f}
		res, err := guard.Call(context.Background(), json.RawMessage(`{"command":`+quoteJSON(cmd)+`}`), nil)
		if err != nil || res.IsError || f.calls != 1 {
			t.Fatalf("expected %q to pass: err=%v res=%+v calls=%d", cmd, err, res, f.calls)
		}
	}
}

func TestBlockedBashCommandReasonDirect(t *testing.T) {
	if r := blockedBashCommandReason("iptables -S NAXIA_EGRESS"); r == "" {
		t.Fatal("expected iptables command to be blocked")
	}
	if r := blockedBashCommandReason("getent hosts example.com"); r == "" {
		t.Fatal("expected getent hosts to be blocked")
	}
	if r := blockedBashCommandReason("getent passwd root"); r != "" {
		t.Fatalf("expected getent passwd to pass, got %q", r)
	}
}

func quoteJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
