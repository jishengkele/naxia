package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

type fakeShellTool struct {
	calls int
}

func (f *fakeShellTool) Name() string                           { return "Bash" }
func (f *fakeShellTool) Description() string                    { return "" }
func (f *fakeShellTool) Prompt() string                         { return "" }
func (f *fakeShellTool) InputSchema() map[string]any            { return nil }
func (f *fakeShellTool) IsReadOnly(json.RawMessage) bool        { return false }
func (f *fakeShellTool) IsConcurrencySafe(json.RawMessage) bool { return false }
func (f *fakeShellTool) CheckPermissions(context.Context, json.RawMessage, permission.Context) permission.Decision {
	return permission.Decision{}
}
func (f *fakeShellTool) Call(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
	f.calls++
	return actool.Text("called"), nil
}

func TestLongestLiteralSleepSeconds(t *testing.T) {
	cases := []struct {
		cmd  string
		want int
		ok   bool
	}{
		{"sleep 300", 300, true},
		{"sleep 30", 30, true},
		{"sleep 31", 31, true},
		{"sleep 5m", 300, true},
		{"sleep 1.5m", 90, true},
		{"sleep 0.5h", 1800, true},
		{"echo hi; sleep 240; cat out.txt", 240, true},
		{"for i in 1 2 3; do sleep 10; done", 10, true},
		{"sleep \"$N\"", 0, false},
		{"cat /tmp/out.txt", 0, false},
		{"sleep -- 120", 120, true},
	}
	for _, c := range cases {
		got, ok := longestLiteralSleepSeconds(c.cmd)
		if ok != c.ok || got != c.want {
			t.Errorf("longestLiteralSleepSeconds(%q) = (%d,%v), want (%d,%v)", c.cmd, got, ok, c.want, c.ok)
		}
	}
}

func TestShellBudgetGuardBlocksLongSleep(t *testing.T) {
	f := &fakeShellTool{}
	guard := shellBudgetGuardTool{CoreTool: f, deadline: time.Now().Add(15 * time.Minute)}
	res, err := guard.Call(context.Background(), json.RawMessage(`{"command":"sleep 240; echo done"}`), nil)
	if err != nil || !res.IsError {
		t.Fatalf("expected long sleep to be refused: err=%v res=%+v", err, res)
	}
	if f.calls != 0 {
		t.Fatalf("underlying tool must not run when guard blocks, calls=%d", f.calls)
	}
	if !strings.Contains(res.Flatten(), "sleep 240") {
		t.Fatalf("refusal should name the detected sleep, got %q", res.Flatten())
	}

	// <=30s is allowed.
	res, err = guard.Call(context.Background(), json.RawMessage(`{"command":"sleep 30; curl -sS -m 10 http://example.com"}`), nil)
	if err != nil || res.IsError || f.calls != 1 {
		t.Fatalf("expected short sleep to pass: err=%v res=%+v calls=%d", err, res, f.calls)
	}
}

func TestShellBudgetGuardBlocksWhenBudgetNearlyGone(t *testing.T) {
	f := &fakeShellTool{}
	guard := shellBudgetGuardTool{CoreTool: f, deadline: time.Now().Add(30 * time.Second)}
	res, err := guard.Call(context.Background(), json.RawMessage(`{"command":"id"}`), nil)
	if err != nil || !res.IsError {
		t.Fatalf("expected command in wrap-up reserve to be refused: err=%v res=%+v", err, res)
	}
	if f.calls != 0 {
		t.Fatalf("underlying tool must not run in reserve, calls=%d", f.calls)
	}
	if !strings.Contains(res.Flatten(), "工具未执行") {
		t.Fatalf("unexpected refusal: %q", res.Flatten())
	}
}

func TestShellBudgetGuardAllowsWhenTimeRemains(t *testing.T) {
	f := &fakeShellTool{}
	guard := shellBudgetGuardTool{CoreTool: f, deadline: time.Now().Add(10 * time.Minute)}
	res, err := guard.Call(context.Background(), json.RawMessage(`{"command":"id"}`), nil)
	if err != nil || res.IsError || f.calls != 1 {
		t.Fatalf("expected command to pass: err=%v res=%+v calls=%d", err, res, f.calls)
	}
}
