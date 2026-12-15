package agent

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/Autumn-27/norma/agentcore"
	actool "github.com/Autumn-27/norma/tool"
)

// webSearchRetryDelays 是 ddgs 被限流（HTTP 202/429）时的重试节奏：首次不等，
// 之后各等 2 秒、6 秒再试。
var webSearchRetryDelays = []time.Duration{0, 2 * time.Second, 6 * time.Second}

// attachRetryingWebSearch 在联网搜索启用时，把 norma 自带的 web_search 换成
// 带限流重试的包装。DuckDuckGo 的 HTML 端点在短时间内多次查询会回 202，一次失败
// 就让 agent 白费一个回合（#29 实测 09:49–10:11 UTC 连续多次 202，只能手动改走
// WebFetch）。这里只针对限流类错误重试，其它错误原样返回。构造失败时保持原样，
// 让 agentcore 自己的构造路径照旧报错/丢工具，避免改变既有行为。
func attachRetryingWebSearch(opts *agentcore.Options, ws WebSearchOpts) {
	if opts == nil || !ws.Enabled {
		return
	}
	inner, err := actool.NewWebSearch(actool.WebSearchConfig{
		Backend:         ws.Backend,
		BraveAPIKey:     ws.BraveKey,
		TavilyAPIKey:    ws.TavilyKey,
		DeepSeekBaseURL: ws.DeepSeekBaseURL,
		DeepSeekAPIKey:  ws.DeepSeekAPIKey,
		DeepSeekModel:   ws.DeepSeekModel,
		Proxy:           ws.Proxy,
	})
	if err != nil || inner == nil {
		return
	}
	opts.EnableWebSearch = false // 防止 agentcore 再追加一份同名 web_search
	opts.Tools = append(opts.Tools, &retryingWebSearchTool{CoreTool: inner})
}

type retryingWebSearchTool struct{ actool.CoreTool }

func (t *retryingWebSearchTool) Call(ctx context.Context, input json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
	var res actool.Result
	var err error
	for i, d := range webSearchRetryDelays {
		if i > 0 {
			select {
			case <-ctx.Done():
				return actool.Result{}, ctx.Err()
			case <-time.After(d):
			}
		}
		res, err = t.CoreTool.Call(ctx, input, tc)
		if err != nil || !webSearchRateLimited(res) {
			return res, err
		}
	}
	return res, err
}

// webSearchRateLimited 识别 norma ddgs provider 的限流错误文案（tool 以
// IsError 结果返回：Error searching web via ddgs: DuckDuckGo is rate-limiting
// (HTTP 202) / HTTP 429 / Too Many Requests）。
func webSearchRateLimited(r actool.Result) bool {
	if !r.IsError {
		return false
	}
	for _, b := range r.Content {
		s := b.Text
		if strings.Contains(s, "rate-limiting") || strings.Contains(s, "HTTP 202") ||
			strings.Contains(s, "HTTP 429") || strings.Contains(s, "Too Many Requests") {
			return true
		}
	}
	return false
}
