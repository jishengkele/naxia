package agent

import (
	"strings"
	"testing"
)

func TestProxyEnvEmptyIsNil(t *testing.T) {
	if env := proxyEnv("", ""); env != nil {
		t.Fatalf("proxyEnv(\"\", \"\") = %v, want nil (direct)", env)
	}
}

func TestProxyEnvSetsAllProxyForSocks5(t *testing.T) {
	// Capture-off egress path: a socks5 proxy, no MITM CA. ALL_PROXY must be set
	// (curl reads socks5 only from there), and no CA vars should appear.
	env := proxyEnv("socks5://10.0.0.1:1080", "")
	has := func(prefix string) bool {
		for _, e := range env {
			if strings.HasPrefix(e, prefix) {
				return true
			}
		}
		return false
	}
	for _, want := range []string{"HTTP_PROXY=", "HTTPS_PROXY=", "ALL_PROXY=", "all_proxy="} {
		if !has(want) {
			t.Errorf("proxyEnv missing %s: %v", want, env)
		}
	}
	if has("SSL_CERT_FILE=") || has("CURL_CA_BUNDLE=") {
		t.Errorf("proxyEnv without CA must not inject CA vars: %v", env)
	}
}

// TestProxyEnvUpgradesSocks5ToRemoteResolve pins the anti-leak guarantee: a plain
// socks5:// upstream must reach the child process as socks5h://. Otherwise curl
// resolves the target name itself and the query leaves from the host's resolver,
// exposing the operator's real IP to the target's DNS even though the TCP session
// is proxied.
func TestProxyEnvUpgradesSocks5ToRemoteResolve(t *testing.T) {
	const in = "socks5://user:p%40ss@10.0.0.1:1080"
	env := proxyEnv(in, "")
	want := "socks5h://user:p%40ss@10.0.0.1:1080"
	found := 0
	for _, e := range env {
		if strings.HasPrefix(e, "ALL_PROXY=") {
			if e != "ALL_PROXY="+want {
				t.Errorf("ALL_PROXY = %q, want %q", e, want)
			}
			found++
		}
		if strings.Contains(e, "socks5://") {
			t.Errorf("proxyEnv leaked a locally-resolving socks5:// URL: %q", e)
		}
	}
	if found != 1 {
		t.Errorf("expected exactly one ALL_PROXY entry, got %d in %v", found, env)
	}
}

// TestProxyEnvLeavesExplicitSchemesAlone makes sure the upgrade is narrowly
// scoped: socks5h (already remote), http and https must pass through untouched.
func TestProxyEnvLeavesExplicitSchemesAlone(t *testing.T) {
	cases := []string{
		"socks5h://10.0.0.1:1080",
		"http://127.0.0.1:8788",
		"https://proxy.example:8443",
	}
	for _, in := range cases {
		env := proxyEnv(in, "")
		var got string
		for _, e := range env {
			if strings.HasPrefix(e, "ALL_PROXY=") {
				got = strings.TrimPrefix(e, "ALL_PROXY=")
			}
		}
		if got != in {
			t.Errorf("proxyEnv(%q) rewrote the address to %q", in, got)
		}
	}
}

func TestProxyEnvInjectsCAWhenRecording(t *testing.T) {
	env := proxyEnv("http://127.0.0.1:8788", "/data/ca.pem")
	has := func(prefix string) bool {
		for _, e := range env {
			if strings.HasPrefix(e, prefix) {
				return true
			}
		}
		return false
	}
	for _, want := range []string{"SSL_CERT_FILE=", "CURL_CA_BUNDLE=", "REQUESTS_CA_BUNDLE=", "NODE_EXTRA_CA_CERTS="} {
		if !has(want) {
			t.Errorf("proxyEnv with CA missing %s: %v", want, env)
		}
	}
}
