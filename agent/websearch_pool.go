package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

const (
	WebSearchProviderTavily = "tavily"
	WebSearchProviderExa    = "exa"
	WebSearchProviderDDGS   = "ddgs"

	webSearchTavilyEndpoint = "https://api.tavily.com/search"
	webSearchExaEndpoint    = "https://api.exa.ai/search"

	defaultTavilyMonthlyLimit = 1000
	defaultExaMonthlyLimit    = 100

	webSearchKeyMinInterval = time.Second
	webSearchCacheTTL       = 20 * time.Minute
	webSearchCacheMax       = 256
	webSearchDDGSCooldown   = 5 * time.Minute
)

// WebSearchKeyInfo is the public (secret-free) view of one pooled API key.
type WebSearchKeyInfo struct {
	ID              string `json:"id"`
	Hint            string `json:"hint"`
	Enabled         bool   `json:"enabled"`
	Used            int    `json:"used"`
	MonthlyLimit    int    `json:"monthly_limit"`
	Status          string `json:"status"`
	LastError       string `json:"last_error,omitempty"`
	CooldownSeconds int64  `json:"cooldown_seconds,omitempty"`
	LastUsedAt      string `json:"last_used_at,omitempty"`
}

// WebSearchDDGSStatus describes the no-key final fallback.
type WebSearchDDGSStatus struct {
	Status          string `json:"status"`
	LastError       string `json:"last_error,omitempty"`
	CooldownSeconds int64  `json:"cooldown_seconds,omitempty"`
}

// WebSearchStatus is the runtime snapshot returned by the settings API.
type WebSearchStatus struct {
	Enabled      bool                `json:"enabled"`
	Tavily       []WebSearchKeyInfo  `json:"tavily_keys"`
	Exa          []WebSearchKeyInfo  `json:"exa_keys"`
	DDGS         WebSearchDDGSStatus `json:"ddgs"`
	CacheEntries int                 `json:"cache_entries"`
}

type webSearchKey struct {
	id            string
	key           string
	enabled       bool
	used          int
	period        string
	monthlyLimit  int
	cooldownUntil time.Time
	lastAllowed   time.Time
	lastError     string
	status        string
	lastUsed      time.Time
}

type webSearchCacheEntry struct {
	provider string
	results  []actool.SearchResult
	expires  time.Time
}

// WebSearchPool holds shared runtime state for all agents: round-robin API key
// state, cooldowns, monthly counters, query cache and the ddgs fallback state.
// It is safe for concurrent use.
type WebSearchPool struct {
	mu        sync.Mutex
	enabled   bool
	proxy     string
	client    *http.Client
	tavily    []*webSearchKey
	exa       []*webSearchKey
	rrTavily  int
	rrExa     int
	ddgStatus string
	ddgErr    string
	ddgCool   time.Time
	cache     map[string]webSearchCacheEntry

	// test hooks (nil → defaults)
	nowFunc        func() time.Time
	tavilyEndpoint string
	exaEndpoint    string
	ddgsSearch     func(ctx context.Context, query string, limit int) ([]actool.SearchResult, error)
}

func webSearchKeyID(key string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(key)))
	return hex.EncodeToString(sum[:6])
}

// WebSearchKeyID is the stable public identifier for a pooled API key (used by
// the settings UI to remove a key without ever receiving its plaintext).
func WebSearchKeyID(key string) string { return webSearchKeyID(key) }

func webSearchKeyHint(key string) string {
	k := strings.TrimSpace(key)
	if len(k) <= 10 {
		if len(k) <= 2 {
			return "***"
		}
		return k[:2] + "…"
	}
	return k[:6] + "…" + k[len(k)-4:]
}

func newWebSearchHTTPClient(proxy string) *http.Client {
	tr := &http.Transport{}
	if strings.TrimSpace(proxy) != "" {
		if u, err := url.Parse(strings.TrimSpace(proxy)); err == nil {
			tr.Proxy = http.ProxyURL(u)
		}
	}
	return &http.Client{Transport: tr, Timeout: 30 * time.Second}
}

func NewWebSearchPool(enabled bool, proxy string, tavilyKeys, exaKeys []string) *WebSearchPool {
	p := &WebSearchPool{
		cache:          map[string]webSearchCacheEntry{},
		nowFunc:        time.Now,
		tavilyEndpoint: webSearchTavilyEndpoint,
		exaEndpoint:    webSearchExaEndpoint,
		ddgStatus:      "idle",
	}
	p.Configure(enabled, proxy, tavilyKeys, exaKeys)
	return p
}

func (p *WebSearchPool) now() time.Time {
	if p != nil && p.nowFunc != nil {
		return p.nowFunc()
	}
	return time.Now()
}

// Configure replaces the key lists while preserving runtime health/usage for
// keys that remain in the pool (matched by stable key id).
func (p *WebSearchPool) Configure(enabled bool, proxy string, tavilyKeys, exaKeys []string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.enabled = enabled
	proxy = strings.TrimSpace(proxy)
	if p.client == nil || p.proxy != proxy {
		p.proxy = proxy
		p.client = newWebSearchHTTPClient(proxy)
	}
	p.tavily = reconcileWebSearchKeys(p.tavily, tavilyKeys, defaultTavilyMonthlyLimit)
	p.exa = reconcileWebSearchKeys(p.exa, exaKeys, defaultExaMonthlyLimit)
}

func reconcileWebSearchKeys(old []*webSearchKey, keys []string, defaultLimit int) []*webSearchKey {
	byID := make(map[string]*webSearchKey, len(old))
	for _, k := range old {
		if k != nil {
			byID[k.id] = k
		}
	}
	out := make([]*webSearchKey, 0, len(keys))
	seen := map[string]bool{}
	for _, raw := range keys {
		key := strings.TrimSpace(raw)
		if key == "" {
			continue
		}
		id := webSearchKeyID(key)
		if seen[id] {
			continue
		}
		seen[id] = true
		if oldKey, ok := byID[id]; ok {
			oldKey.key = key
			if oldKey.monthlyLimit <= 0 {
				oldKey.monthlyLimit = defaultLimit
			}
			out = append(out, oldKey)
			continue
		}
		out = append(out, &webSearchKey{
			id:           id,
			key:          key,
			enabled:      true,
			monthlyLimit: defaultLimit,
			status:       "idle",
		})
	}
	return out
}

func (p *WebSearchPool) keysLocked(provider string) ([]*webSearchKey, *int) {
	if provider == WebSearchProviderTavily {
		return p.tavily, &p.rrTavily
	}
	return p.exa, &p.rrExa
}

func (p *WebSearchPool) rollMonthLocked(k *webSearchKey, now time.Time) {
	period := now.Format("2006-01")
	if k.period != period {
		k.period = period
		k.used = 0
		if k.status == "quota_exhausted" || k.status == "rate_limited" {
			k.status = "idle"
			k.cooldownUntil = time.Time{}
		}
	}
	// Cooldown expiry: a rate-limited/error key becomes selectable again.
	if (k.status == "rate_limited" || k.status == "error") && !k.cooldownUntil.After(now) {
		k.status = "idle"
	}
}

func (p *WebSearchPool) Status() WebSearchStatus {
	if p == nil {
		return WebSearchStatus{Enabled: false, Tavily: []WebSearchKeyInfo{}, Exa: []WebSearchKeyInfo{}, DDGS: WebSearchDDGSStatus{Status: "idle"}}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	st := WebSearchStatus{
		Enabled:      p.enabled,
		Tavily:       make([]WebSearchKeyInfo, 0, len(p.tavily)),
		Exa:          make([]WebSearchKeyInfo, 0, len(p.exa)),
		CacheEntries: len(p.cache),
	}
	for _, k := range p.tavily {
		st.Tavily = append(st.Tavily, p.keyInfoLocked(k, now))
	}
	for _, k := range p.exa {
		st.Exa = append(st.Exa, p.keyInfoLocked(k, now))
	}
	st.DDGS = WebSearchDDGSStatus{Status: p.ddgStatus}
	if st.DDGS.Status == "" {
		st.DDGS.Status = "idle"
	}
	st.DDGS.LastError = p.ddgErr
	if p.ddgCool.After(now) {
		st.DDGS.CooldownSeconds = int64(p.ddgCool.Sub(now).Seconds()) + 1
	}
	return st
}

func (p *WebSearchPool) keyInfoLocked(k *webSearchKey, now time.Time) WebSearchKeyInfo {
	p.rollMonthLocked(k, now)
	info := WebSearchKeyInfo{
		ID:           k.id,
		Hint:         webSearchKeyHint(k.key),
		Enabled:      k.enabled,
		Used:         k.used,
		MonthlyLimit: k.monthlyLimit,
		Status:       k.status,
		LastError:    k.lastError,
	}
	if info.Status == "" {
		info.Status = "idle"
	}
	if k.cooldownUntil.After(now) {
		info.CooldownSeconds = int64(k.cooldownUntil.Sub(now).Seconds()) + 1
	}
	if !k.lastUsed.IsZero() {
		info.LastUsedAt = k.lastUsed.Format(time.RFC3339)
	}
	return info
}

// Search runs the provider chain Tavily → Exa → DuckDuckGo (ddgs).
// It returns the provider that produced the results.
func (p *WebSearchPool) Search(ctx context.Context, query string, limit int) (string, []actool.SearchResult, error) {
	if p == nil {
		return "", nil, fmt.Errorf("web search is disabled")
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return "", nil, fmt.Errorf("query must not be empty")
	}
	if limit <= 0 {
		limit = 5
	}
	if limit > 20 {
		limit = 20
	}
	p.mu.Lock()
	if !p.enabled {
		p.mu.Unlock()
		return "", nil, fmt.Errorf("web search is disabled")
	}
	cacheKey := strings.ToLower(strings.Join(strings.Fields(query), " ")) + "|" + fmt.Sprint(limit)
	if ce, ok := p.cache[cacheKey]; ok && p.now().Before(ce.expires) {
		results := append([]actool.SearchResult(nil), ce.results...)
		provider := ce.provider
		p.mu.Unlock()
		return provider, results, nil
	}
	p.mu.Unlock()

	var errs []string
	emptyProvider := ""
	for _, provider := range []string{WebSearchProviderTavily, WebSearchProviderExa} {
		results, configured, err := p.searchWithKeys(ctx, provider, query, limit)
		if err == nil {
			if len(results) > 0 {
				p.storeCache(cacheKey, provider, results)
				return provider, results, nil
			}
			if configured {
				emptyProvider = provider
			}
			continue
		}
		errs = append(errs, provider+": "+err.Error())
		if ctx.Err() != nil {
			break
		}
	}

	if ctx.Err() == nil {
		results, err := p.searchDDGS(ctx, query, limit)
		if err == nil {
			if len(results) > 0 {
				p.storeCache(cacheKey, WebSearchProviderDDGS, results)
				return WebSearchProviderDDGS, results, nil
			}
			if emptyProvider == "" {
				emptyProvider = WebSearchProviderDDGS
			}
		} else {
			errs = append(errs, "ddgs: "+err.Error())
		}
	}

	if emptyProvider != "" && len(errs) == 0 {
		return emptyProvider, []actool.SearchResult{}, nil
	}
	if len(errs) == 0 {
		errs = append(errs, "no search provider configured")
	}
	return "", nil, fmt.Errorf("all search providers failed: %s", strings.Join(errs, "; "))
}

func (p *WebSearchPool) storeCache(cacheKey, provider string, results []actool.SearchResult) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.cache) >= webSearchCacheMax {
		now := p.now()
		for k, v := range p.cache {
			if !now.Before(v.expires) {
				delete(p.cache, k)
			}
		}
		if len(p.cache) >= webSearchCacheMax {
			p.cache = map[string]webSearchCacheEntry{}
		}
	}
	p.cache[cacheKey] = webSearchCacheEntry{
		provider: provider,
		results:  append([]actool.SearchResult(nil), results...),
		expires:  p.now().Add(webSearchCacheTTL),
	}
}

func (p *WebSearchPool) searchWithKeys(ctx context.Context, provider, query string, limit int) ([]actool.SearchResult, bool, error) {
	p.mu.Lock()
	keys, rr := p.keysLocked(provider)
	total := len(keys)
	p.mu.Unlock()
	if total == 0 {
		return nil, false, nil
	}
	var lastErr error
	tried := 0
	for i := 0; i < total; i++ {
		p.mu.Lock()
		keys, rr = p.keysLocked(provider)
		now := p.now()
		var chosen *webSearchKey
		var wait time.Duration
		start := *rr
		for off := 0; off < len(keys); off++ {
			idx := (start + off) % len(keys)
			k := keys[idx]
			p.rollMonthLocked(k, now)
			if !k.enabled || k.status == "invalid" || k.status == "quota_exhausted" || k.used >= k.monthlyLimit {
				continue
			}
			if k.cooldownUntil.After(now) {
				continue
			}
			chosen = k
			*rr = (idx + 1) % len(keys)
			if k.lastAllowed.After(now) {
				wait = k.lastAllowed.Sub(now)
			}
			chosen.used++
			chosen.lastUsed = now
			chosen.lastAllowed = now.Add(webSearchKeyMinInterval)
			break
		}
		if chosen == nil {
			p.mu.Unlock()
			if lastErr != nil {
				break
			}
			return nil, true, fmt.Errorf("all %d keys unavailable (disabled/cooldown/invalid/quota exhausted)", len(keys))
		}
		keyValue, keyID := chosen.key, chosen.id
		p.mu.Unlock()
		tried++
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, true, ctx.Err()
			case <-timer.C:
			}
		}
		results, class, cooldown, err := p.callProvider(ctx, provider, keyValue, query, limit)
		if err == nil {
			p.mu.Lock()
			if k := p.findKeyLocked(provider, keyID); k != nil {
				k.status = "ok"
				k.lastError = ""
				k.cooldownUntil = time.Time{}
			}
			p.mu.Unlock()
			return results, true, nil
		}
		p.markKeyFailure(provider, keyID, class, err.Error(), cooldown)
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("all %d keys failed", total)
	}
	_ = tried
	return nil, true, lastErr
}

func (p *WebSearchPool) findKeyLocked(provider, id string) *webSearchKey {
	keys, _ := p.keysLocked(provider)
	for _, k := range keys {
		if k.id == id {
			return k
		}
	}
	return nil
}

func (p *WebSearchPool) markKeyFailure(provider, id, class, msg string, cooldown time.Duration) {
	if len(msg) > 300 {
		msg = msg[:300]
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	k := p.findKeyLocked(provider, id)
	if k == nil {
		return
	}
	k.lastError = msg
	switch class {
	case "invalid":
		k.status = "invalid"
		k.cooldownUntil = time.Time{}
	case "quota_exhausted":
		k.status = "quota_exhausted"
		if cooldown <= 0 {
			cooldown = time.Hour
		}
		k.cooldownUntil = p.now().Add(cooldown)
	case "rate_limited":
		k.status = "rate_limited"
		if cooldown <= 0 {
			cooldown = 60 * time.Second
		}
		k.cooldownUntil = p.now().Add(cooldown)
	default:
		k.status = "error"
		if cooldown <= 0 {
			cooldown = 30 * time.Second
		}
		k.cooldownUntil = p.now().Add(cooldown)
	}
}

func (p *WebSearchPool) searchDDGS(ctx context.Context, query string, limit int) ([]actool.SearchResult, error) {
	p.mu.Lock()
	now := p.now()
	if p.ddgCool.After(now) {
		left := int(p.ddgCool.Sub(now).Seconds()) + 1
		errMsg := p.ddgErr
		p.mu.Unlock()
		return nil, fmt.Errorf("cooling down %ds (%s)", left, errMsg)
	}
	proxy := p.proxy
	fn := p.ddgsSearch
	p.mu.Unlock()

	var results []actool.SearchResult
	var err error
	if fn != nil {
		results, err = fn(ctx, query, limit)
	} else {
		results, err = actool.WebSearchProbe(ctx, actool.WebSearchConfig{Backend: "ddgs", Proxy: proxy}, query, limit)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err != nil {
		p.ddgErr = err.Error()
		if len(p.ddgErr) > 300 {
			p.ddgErr = p.ddgErr[:300]
		}
		if webSearchRateLimited(actool.Errorf(err.Error())) {
			p.ddgStatus = "rate_limited"
			p.ddgCool = now.Add(webSearchDDGSCooldown)
		} else {
			p.ddgStatus = "error"
			p.ddgCool = now.Add(30 * time.Second)
		}
		return nil, err
	}
	p.ddgStatus = "ok"
	p.ddgErr = ""
	p.ddgCool = time.Time{}
	return results, nil
}

func (p *WebSearchPool) callProvider(ctx context.Context, provider, key, query string, limit int) ([]actool.SearchResult, string, time.Duration, error) {
	p.mu.Lock()
	client := p.client
	endpoint := p.tavilyEndpoint
	if provider == WebSearchProviderExa {
		endpoint = p.exaEndpoint
	}
	p.mu.Unlock()
	if client == nil {
		client = newWebSearchHTTPClient(p.proxy)
	}
	if strings.TrimSpace(endpoint) == "" {
		if provider == WebSearchProviderExa {
			endpoint = webSearchExaEndpoint
		} else {
			endpoint = webSearchTavilyEndpoint
		}
	}
	if provider == WebSearchProviderExa {
		return p.callExa(ctx, client, endpoint, key, query, limit)
	}
	return p.callTavily(ctx, client, endpoint, key, query, limit)
}

func classifyWebSearchHTTP(status int, body string) (string, time.Duration) {
	lower := strings.ToLower(body)
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return "invalid", 0
	case status == http.StatusTooManyRequests:
		return "rate_limited", 60 * time.Second
	case status == http.StatusPaymentRequired || strings.Contains(lower, "quota") || strings.Contains(lower, "usage limit") || strings.Contains(lower, "credit"):
		return "quota_exhausted", time.Hour
	default:
		return "error", 30 * time.Second
	}
}

func readSearchBody(resp *http.Response) string {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	return string(raw)
}

func (p *WebSearchPool) callTavily(ctx context.Context, client *http.Client, endpoint, key, query string, limit int) ([]actool.SearchResult, string, time.Duration, error) {
	body, _ := json.Marshal(map[string]any{
		"query":        query,
		"max_results":  limit,
		"search_depth": "basic",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(body)))
	if err != nil {
		return nil, "error", 30 * time.Second, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := client.Do(req)
	if err != nil {
		return nil, "error", 30 * time.Second, fmt.Errorf("Tavily request failed: %w", err)
	}
	defer resp.Body.Close()
	rawText := readSearchBody(resp)
	if resp.StatusCode != http.StatusOK {
		class, cool := classifyWebSearchHTTP(resp.StatusCode, rawText)
		return nil, class, cool, fmt.Errorf("Tavily HTTP %d: %s", resp.StatusCode, truncateError(rawText))
	}
	var payload struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(rawText), &payload); err != nil {
		return nil, "error", 30 * time.Second, fmt.Errorf("parse Tavily response: %w", err)
	}
	out := make([]actool.SearchResult, 0, len(payload.Results))
	for _, r := range payload.Results {
		if len(out) >= limit {
			break
		}
		out = append(out, actool.SearchResult{Title: r.Title, URL: r.URL, Description: r.Content, Position: len(out) + 1})
	}
	return out, "ok", 0, nil
}

func (p *WebSearchPool) callExa(ctx context.Context, client *http.Client, endpoint, key, query string, limit int) ([]actool.SearchResult, string, time.Duration, error) {
	body, _ := json.Marshal(map[string]any{
		"query":      query,
		"numResults": limit,
		"type":       "auto",
		"contents": map[string]any{
			"text": map[string]any{"maxCharacters": 600},
		},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(body)))
	if err != nil {
		return nil, "error", 30 * time.Second, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-api-key", key)
	resp, err := client.Do(req)
	if err != nil {
		return nil, "error", 30 * time.Second, fmt.Errorf("Exa request failed: %w", err)
	}
	defer resp.Body.Close()
	rawText := readSearchBody(resp)
	if resp.StatusCode != http.StatusOK {
		class, cool := classifyWebSearchHTTP(resp.StatusCode, rawText)
		return nil, class, cool, fmt.Errorf("Exa HTTP %d: %s", resp.StatusCode, truncateError(rawText))
	}
	var payload struct {
		Results []struct {
			Title      string   `json:"title"`
			URL        string   `json:"url"`
			Text       string   `json:"text"`
			Highlights []string `json:"highlights"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(rawText), &payload); err != nil {
		return nil, "error", 30 * time.Second, fmt.Errorf("parse Exa response: %w", err)
	}
	out := make([]actool.SearchResult, 0, len(payload.Results))
	for _, r := range payload.Results {
		if len(out) >= limit {
			break
		}
		desc := strings.TrimSpace(r.Text)
		if desc == "" {
			desc = strings.Join(r.Highlights, "\n")
		}
		out = append(out, actool.SearchResult{Title: r.Title, URL: r.URL, Description: desc, Position: len(out) + 1})
	}
	return out, "ok", 0, nil
}

func truncateError(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

func newWebSearchTool(pool *WebSearchPool) actool.CoreTool {
	return actool.Build(actool.Spec{
		Name:        "web_search",
		Description: "Search the web and return a ranked list of results (title, URL, description). Automatic failover chain: Tavily (multi-key round robin) → Exa (multi-key round robin) → DuckDuckGo (ddgs). Metadata only; use WebFetch for full content.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "The search query."},
				"limit": map[string]any{"type": "integer", "description": "Maximum number of results (1-20). Default 5.", "minimum": 1, "maximum": 20},
			},
			"required": []any{"query"},
		},
		ReadOnly:   func(json.RawMessage) bool { return true },
		Concurrent: func(json.RawMessage) bool { return true },
		Permissions: func(_ context.Context, input json.RawMessage, _ permission.Context) permission.Decision {
			var in struct {
				Query string `json:"query"`
			}
			_ = json.Unmarshal(input, &in)
			return permission.AskUser("web search: " + in.Query)
		},
		Run: func(ctx context.Context, input json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
			var in struct {
				Query string `json:"query"`
				Limit int    `json:"limit"`
			}
			if err := json.Unmarshal(input, &in); err != nil {
				return actool.Errorf("invalid web_search input: " + err.Error()), nil
			}
			q := strings.TrimSpace(in.Query)
			if q == "" {
				return actool.Errorf("Error: query must not be empty"), nil
			}
			limit := in.Limit
			if limit <= 0 {
				limit = 5
			}
			if limit > 20 {
				limit = 20
			}
			cctx, cancel := context.WithTimeout(ctx, 45*time.Second)
			defer cancel()
			provider, results, err := pool.Search(cctx, q, limit)
			if err != nil {
				return actool.Errorf("Error searching web: " + err.Error()), nil
			}
			out := map[string]any{
				"backend": provider,
				"query":   q,
				"count":   len(results),
				"results": results,
			}
			b, err := json.Marshal(out)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			return actool.Text(string(b)), nil
		},
	})
}
