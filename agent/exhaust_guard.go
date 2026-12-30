package agent

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/jishengkele/naxia/db"
)

// plannerExhaustedStreakLimit is the number of consecutive exhausted intents
// anchored on the same asset after which planner add_intent is refused.
//
// Rationale: a slow synchronous channel (webshell/HTTP shell) can burn the whole
// per-run wall-clock budget in retries. The planner then reads "exhausted" and
// automatically dispatches a continuation on the same asset, which burns another
// full budget — the loop observed in production. After three in a row, automatic
// continuation stops and the operator decides. Direct operator intents (added by
// the main agent) are not subject to this guard because their ToolSet worker is
// not "planner".
const plannerExhaustedStreakLimit = 3

// overlappingAnchors reports whether a and b share at least one asset id.
func overlappingAnchors(a, b []int64) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y && x != 0 {
				return true
			}
		}
	}
	return false
}

// plannerExhaustedStreak counts how many of the newest-first terminal intents
// form an unbroken run of "exhausted" states whose asset_ids overlap anchors.
// It returns the streak length and the intent ids forming it.
func plannerExhaustedStreak(recent []*db.Node, anchors []int64) (int, []int64) {
	if len(anchors) == 0 {
		return 0, nil
	}
	streak := 0
	ids := make([]int64, 0, len(recent))
	for _, n := range recent {
		if n == nil || n.State != "exhausted" {
			break
		}
		if !overlappingAnchors(intentAssetIDs(n), anchors) {
			break
		}
		streak++
		ids = append(ids, n.ID)
	}
	return streak, ids
}

// plannerExhaustedError renders the add_intent refusal message, including the
// recent exhausted intent ids so the planner can inspect them with
// get_worker_trace before changing plan.
func plannerExhaustedError(streak int, ids []int64) error {
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, "#"+strconv.FormatInt(id, 10))
	}
	return fmt.Errorf("连续耗尽熔断：同一资产上最近 %d 条意图均以 exhausted 结束（%s）。本次 add_intent 未执行——不要继续自动续派同一资产：先 get_worker_trace 看它们卡在哪（常见是同步通道被反复重试/长命令吃光 20 分钟预算），在 plan 里写明阻塞点与需要操作者做什么，或改派其它资产上的本质不同方向；操作者经主 Agent 直投的意图不受此限制", streak, strings.Join(parts, "、"))
}
