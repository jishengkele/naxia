package agent

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

type fakeRateLimitedWebTool struct {
	calls     int
	failUntil int // first failUntil calls return the ddgs 202 message
}

func (f *fakeRateLimitedWebTool) Name() string              { return "web_search" }
func (f *fakeRateLimitedWebTool) Description() string       { return "" }
func (f *fakeRateLimitedWebTool) Prompt() string            { return "" }
func (f *fakeRateLimitedWebTool) InputSchema() map[string]any { return nil }
func (f *fakeRateLimitedWebTool) IsReadOnly(json.RawMessage) bool { return true }
func (f *fakeRateLimitedWebTool) IsConcurrencySafe(json.RawMessage) bool { return true }
func (f *fakeRateLimitedWebTool) CheckPermissions(context.Context, json.RawMessage, permission.Context) permission.Decision {
	return permission.Decision{}
}
func (f *fakeRateLimitedWebTool) Call(ctx context.Context, _ json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
	f.calls++
	if f.calls <= f.failUntil {
		return actool.Errorf("Error searching web via ddgs: DuckDuckGo is rate-limiting (HTTP 202); try again later or switch backend"), nil
	}
	return actool.Text(`{"results":[]}`), nil
}

func TestRetryingWebSearchRetriesRateLimited(t *testing.T) {
	old := webSearchRetryDelays
	webSearchRetryDelays = []time.Duration{0, time.Millisecond, time.Millisecond}
	defer func() { webSearchRetryDelays = old }()

	f := &fakeRateLimitedWebTool{failUntil: 1}
	tool := &retryingWebSearchTool{CoreTool: f}
	res, err := tool.Call(context.Background(), json.RawMessage(`{"query":"x"}`), nil)
	if err != nil || res.IsError || f.calls != 2 {
		t.Fatalf("expected retry to succeed on second call: calls=%d isError=%v err=%v", f.calls, res.IsError, err)
	}

	// 持续限流时在有限次数后返回最后一次错误结果。
	f2 := &fakeRateLimitedWebTool{failUntil: 99}
	tool2 := &retryingWebSearchTool{CoreTool: f2}
	res2, _ := tool2.Call(context.Background(), json.RawMessage(`{"query":"x"}`), nil)
	if !res2.IsError || f2.calls != len(webSearchRetryDelays) {
		t.Fatalf("expected %d attempts and final error: calls=%d isError=%v", len(webSearchRetryDelays), f2.calls, res2.IsError)
	}
}
