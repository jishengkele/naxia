package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	actool "github.com/Autumn-27/norma/tool"
)

func TestWebSearchPoolRotatesTavilyKeysOnRateLimit(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		auth := r.Header.Get("Authorization")
		if strings.Contains(auth, "key-one-123456") {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate limit"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"title":"ok","url":"https://example.com/ok","content":"snippet"}]}`))
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	pool := NewWebSearchPool(true, "", []string{"key-one-123456", "key-two-123456"}, nil)
	pool.nowFunc = func() time.Time { return now }
	pool.tavilyEndpoint = srv.URL
	pool.exaEndpoint = srv.URL
	pool.ddgsSearch = func(context.Context, string, int) ([]actool.SearchResult, error) {
		return nil, fmt.Errorf("ddgs should not be called")
	}

	provider, results, err := pool.Search(context.Background(), "test query", 3)
	if err != nil || provider != WebSearchProviderTavily || len(results) != 1 {
		t.Fatalf("first search: provider=%q results=%d err=%v", provider, len(results), err)
	}
	if atomic.LoadInt32(&hits) != 2 {
		t.Fatalf("expected key1 then key2 = 2 requests, got %d", hits)
	}
	st := pool.Status()
	if len(st.Tavily) != 2 || st.Tavily[0].Status != "rate_limited" || st.Tavily[0].CooldownSeconds == 0 {
		t.Fatalf("key1 should be cooling down: %+v", st.Tavily)
	}
	if st.Tavily[1].Status != "ok" || st.Tavily[1].Used != 1 {
		t.Fatalf("key2 should have one successful use: %+v", st.Tavily[1])
	}

	// Advance past the key's min interval: next call must skip the cooling key1
	// and go straight to key2.
	now = now.Add(2 * time.Second)
	if provider, _, err := pool.Search(context.Background(), "another query", 3); err != nil || provider != WebSearchProviderTavily {
		t.Fatalf("second search: provider=%q err=%v", provider, err)
	}
	st = pool.Status()
	if st.Tavily[0].Used != 1 || st.Tavily[1].Used != 2 {
		t.Fatalf("cooling key1 must be skipped: %+v", st.Tavily)
	}
}

func TestWebSearchPoolFallsBackToExa(t *testing.T) {
	tavilySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid api key"}`))
	}))
	defer tavilySrv.Close()
	exaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "exa-key-123456" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"title":"exa hit","url":"https://example.org/a","text":"exa snippet","highlights":[]}]}`))
	}))
	defer exaSrv.Close()

	pool := NewWebSearchPool(true, "", []string{"bad-key-123456"}, []string{"exa-key-123456"})
	pool.tavilyEndpoint = tavilySrv.URL
	pool.exaEndpoint = exaSrv.URL
	pool.ddgsSearch = func(context.Context, string, int) ([]actool.SearchResult, error) {
		return nil, fmt.Errorf("ddgs should not be called")
	}
	provider, results, err := pool.Search(context.Background(), "query", 3)
	if err != nil || provider != WebSearchProviderExa || len(results) != 1 || results[0].URL != "https://example.org/a" {
		t.Fatalf("exa fallback failed: provider=%q results=%+v err=%v", provider, results, err)
	}
	st := pool.Status()
	if st.Tavily[0].Status != "invalid" {
		t.Fatalf("bad tavily key should be invalid: %+v", st.Tavily[0])
	}
	if st.Exa[0].Status != "ok" || st.Exa[0].Used != 1 {
		t.Fatalf("exa key success state wrong: %+v", st.Exa[0])
	}
}

func TestWebSearchPoolCacheAndAggregateFailure(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = w.Write([]byte(`{"results":[{"title":"cached","url":"https://example.com/c","content":"c"}]}`))
	}))
	defer srv.Close()
	pool := NewWebSearchPool(true, "", []string{"tavily-key-123456"}, nil)
	pool.tavilyEndpoint = srv.URL
	provider, _, err := pool.Search(context.Background(), "same query", 2)
	if err != nil || provider != WebSearchProviderTavily {
		t.Fatalf("first call failed: %v", err)
	}
	provider, _, err = pool.Search(context.Background(), "  SAME   query ", 2)
	if err != nil || provider != WebSearchProviderTavily {
		t.Fatalf("second call failed: %v", err)
	}
	if atomic.LoadInt32(&hits) != 1 {
		t.Fatalf("cache should avoid the second request, hits=%d", hits)
	}

	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("bad key"))
	}))
	defer failSrv.Close()
	pool2 := NewWebSearchPool(true, "", []string{"t-123456"}, []string{"e-123456"})
	pool2.tavilyEndpoint = failSrv.URL
	pool2.exaEndpoint = failSrv.URL
	pool2.ddgsSearch = func(context.Context, string, int) ([]actool.SearchResult, error) {
		return nil, fmt.Errorf("ddgs rate-limiting (HTTP 202)")
	}
	if _, _, err := pool2.Search(context.Background(), "q", 2); err == nil || !strings.Contains(err.Error(), "tavily") || !strings.Contains(err.Error(), "exa") || !strings.Contains(err.Error(), "ddgs") {
		t.Fatalf("expected aggregate error naming all providers, got %v", err)
	}
	st := pool2.Status()
	if st.DDGS.Status != "rate_limited" || st.DDGS.CooldownSeconds == 0 {
		t.Fatalf("ddgs rate limit should set cooldown: %+v", st.DDGS)
	}
}

func TestWebSearchKeyHintDoesNotLeakSecret(t *testing.T) {
	key := "tvly-abcdefghijklmnopqrstuvwxyz"
	hint := webSearchKeyHint(key)
	if strings.Contains(hint, "qrstuv") || !strings.Contains(hint, "…") {
		t.Fatalf("hint leaks too much: %q", hint)
	}
	if WebSearchKeyID(key) != webSearchKeyID(key) || len(WebSearchKeyID(key)) != 12 {
		t.Fatalf("unexpected key id: %q", WebSearchKeyID(key))
	}
}
