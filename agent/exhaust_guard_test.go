package agent

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jishengkele/naxia/db"
)

func intentNodeForGuard(id int64, state string, assets ...int64) *db.Node {
	payload, _ := json.Marshal(map[string]any{"summary": "s", "asset_ids": assets})
	return &db.Node{ID: id, Kind: db.KindIntent, State: state, Payload: payload}
}

func TestPlannerExhaustedStreak(t *testing.T) {
	recent := []*db.Node{
		intentNodeForGuard(10907, "exhausted", 18146),
		intentNodeForGuard(10892, "exhausted", 18146),
		intentNodeForGuard(10832, "exhausted", 18146),
		intentNodeForGuard(10758, "done", 18146),
		intentNodeForGuard(10058, "exhausted", 999),
	}

	streak, ids := plannerExhaustedStreak(recent, []int64{18146})
	if streak != 3 || len(ids) != 3 || ids[0] != 10907 || ids[2] != 10832 {
		t.Fatalf("expected streak 3 (10907/10892/10832), got %d ids=%v", streak, ids)
	}

	// A different asset does not inherit the streak.
	if streak, _ := plannerExhaustedStreak(recent, []int64{42}); streak != 0 {
		t.Fatalf("different asset must not be blocked, streak=%d", streak)
	}
}

func TestPlannerExhaustedStreakBreaksOnNonExhaustedOrDifferentAsset(t *testing.T) {
	recent := []*db.Node{
		intentNodeForGuard(3, "exhausted", 7),
		intentNodeForGuard(2, "done", 7),
		intentNodeForGuard(1, "exhausted", 7),
	}
	if streak, _ := plannerExhaustedStreak(recent, []int64{7}); streak != 1 {
		t.Fatalf("done must break the run, got streak=%d", streak)
	}

	other := []*db.Node{
		intentNodeForGuard(3, "exhausted", 7),
		intentNodeForGuard(2, "exhausted", 8),
		intentNodeForGuard(1, "exhausted", 7),
	}
	if streak, _ := plannerExhaustedStreak(other, []int64{7}); streak != 1 {
		t.Fatalf("non-overlapping intent must break the run, got streak=%d", streak)
	}

	if streak, _ := plannerExhaustedStreak(recent, nil); streak != 0 {
		t.Fatalf("empty anchors must not trigger guard, got streak=%d", streak)
	}
}

func TestPlannerExhaustedErrorNamesIdsAndRule(t *testing.T) {
	err := plannerExhaustedError(3, []int64{10907, 10892, 10832})
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	for _, want := range []string{"连续耗尽熔断", "#10907", "#10892", "#10832", "未执行"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error message missing %q: %s", want, msg)
		}
	}
}
