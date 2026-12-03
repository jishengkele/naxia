package server

// scope_coverage.go —— 「声明的目标段到底跑完了没有」。
//
// 背景：模板里的目标原本写成「≥1 个节点 / ≥1 台主机就算达成」，planner 看到一个结果
// 就判定收尾。实测一个 36,864 个 IP 的段，任务只碰了 129 个 IP（0.35%）就完成了。
//
// 平台原有的 coverage 统计（db.Coverage）算的是「已发现资产里测了多少」，分母是发现物
// 而不是声明的段，所以它会显示 36% —— 这个数字和"你的段扫了多少"没有关系，正是它让
// 过早收尾看起来合理。
//
// 这里补的是另一半：按 /24 统计声明段里有多少块真的碰过，并据此拦住过早收尾。
// 为了不让任务永远跑不完，除了「覆盖率达标」还有第二个出口：连续若干轮覆盖率不再增长，
// 说明确实榨不出新东西了，也允许收尾（此时是"穷尽"，不是"偷懒"）。

import (
	"context"
	"fmt"
	"log"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"

	pgdb "github.com/jishengkele/naxia/db"
)

const (
	// scopeCoverageRequiredPct 是允许收尾的最低 /24 覆盖率（百分比）。
	// 100 表示每个 /24 块都得有证据。块内全无响应也算证据——只要上报过（见 measureScope）。
	scopeCoverageRequiredPct = 100.0

	// scopeCoverageMaxStale 是"覆盖率连续多少轮没有增长就放行"。
	// 有了它，即使某些块永远碰不到（黑洞段），任务也能以"已穷尽"收尾而不是卡死。
	scopeCoverageMaxStale = 6

	// maxScopeBlocks 防止一个 /8 之类的超大段把内存和渲染撑爆。
	maxScopeBlocks = 8192
)

var ipv4Pattern = regexp.MustCompile(`\b(?:25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])(?:\.(?:25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])){3}\b`)

// block24Of 把 IP 归一成 "a.b.c" 形式的 /24 前缀。
func block24Of(ip net.IP) string {
	v4 := ip.To4()
	if v4 == nil {
		return ""
	}
	return fmt.Sprintf("%d.%d.%d", v4[0], v4[1], v4[2])
}

// scopeBlocks 把描述填写区里的目标拆成 /24 块清单。
//
// 支持三种写法（与模板填写区一致）：CIDR、起止范围、逗号/换行分隔的 IP 清单。
// 返回去重排序后的块前缀，以及范围内 IP 总数（用于给运营者一个直观量级）。
func scopeBlocks(desc string) ([]string, int) {
	zone := targetZone(desc)
	if strings.TrimSpace(zone) == "" {
		return nil, 0
	}
	seen := map[string]struct{}{}
	totalIPs := 0
	addBlock := func(ip net.IP) bool {
		b := block24Of(ip)
		if b == "" {
			return true
		}
		seen[b] = struct{}{}
		return len(seen) <= maxScopeBlocks
	}
	addRange := func(first, last net.IP) bool {
		f, l := first.To4(), last.To4()
		if f == nil || l == nil {
			return true
		}
		cur := append(net.IP(nil), f...)
		for {
			totalIPs++
			if !addBlock(cur) {
				return false
			}
			if cur.Equal(l) || totalIPs > 1<<22 {
				return true
			}
			for i := 3; i >= 0; i-- {
				cur[i]++
				if cur[i] != 0 {
					break
				}
			}
		}
	}

	fields := strings.FieldsFunc(zone, func(r rune) bool {
		return r == '\n' || r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\r' || r == '，'
	})
	for _, f := range fields {
		tok := strings.TrimSpace(f)
		if tok == "" {
			continue
		}
		// 起止范围 a-b
		if i := strings.Index(tok, "-"); i > 0 {
			a, b := strings.TrimSpace(tok[:i]), strings.TrimSpace(tok[i+1:])
			ia, ib := net.ParseIP(a), net.ParseIP(b)
			if ia != nil && ib != nil {
				if !addRange(ia, ib) {
					break
				}
				continue
			}
		}
		// CIDR
		if strings.Contains(tok, "/") {
			if _, n, err := net.ParseCIDR(tok); err == nil {
				first := n.IP.To4()
				if first == nil {
					continue
				}
				ones, _ := n.Mask.Size()
				size := 1 << (32 - ones)
				last := make(net.IP, 4)
				copy(last, first)
				carry := size - 1
				for i := 3; i >= 0 && carry > 0; i-- {
					v := int(last[i]) + carry
					last[i] = byte(v & 0xff)
					carry = v >> 8
				}
				if !addRange(first, last) {
					break
				}
				continue
			}
		}
		// 单个 IP
		if ip := net.ParseIP(tok); ip != nil && ip.To4() != nil {
			totalIPs++
			if !addBlock(ip) {
				break
			}
		}
	}
	out := make([]string, 0, len(seen))
	for b := range seen {
		out = append(out, b)
	}
	sort.Strings(out)
	return out, totalIPs
}

// scopeCovState 是每一次判定的输入输出，便于接口直接序列化给前端。
type scopeCovState struct {
	Declared     int      `json:"declared_blocks"`   // 声明段折算出的 /24 块数
	Covered      int      `json:"covered_blocks"`    // 有证据的块数
	Pct          float64  `json:"pct"`               // 覆盖率
	TotalIPs     int      `json:"declared_ips"`      // 范围内 IP 总数
	Missing      []string `json:"missing_blocks"`    // 尚未覆盖的块（最多 20 个）
	StaleRounds  int      `json:"stale_rounds"`      // 覆盖率连续未增长的轮数
	RequiredPct  float64  `json:"required_pct"`      // 当前门槛
	MaxStale     int      `json:"max_stale_rounds"`  // 允许"已穷尽"收尾的轮数阈值
	Exhausted    bool     `json:"exhausted"`         // 是否已判定为穷尽（可放行）
	Finished     bool     `json:"finished"`          // 是否已达覆盖率门槛
}

// measureScope 统计声明段里有多少 /24 块已有证据。
//
// 证据来源（两者并集，覆盖"有响应"和"确认无响应"两种情况）：
//  1. assets.ip：探测到存活/有服务的主机；
//  2. 探索图里 fact/intent/finding 的正文：agent 上报过的任何 IP，
//     包括"整段无响应"这种只有文字记录的情况。
func (m *Manager) measureScope(t *Task, blocks []string) map[string]struct{} {
	covered := map[string]struct{}{}
	if m == nil || m.pg == nil || t == nil || len(blocks) == 0 {
		return covered
	}
	inScope := func(b string) bool {
		i := sort.SearchStrings(blocks, b)
		return i < len(blocks) && blocks[i] == b
	}

	taskID, _ := strconv.ParseInt(t.ID, 10, 64)

	// 1) 资产表
	rows, err := m.pg.QueryContext(context.Background(),
		`SELECT ip FROM assets WHERE $1 = ANY(task_ids) AND ip IS NOT NULL AND ip <> ''`, taskID)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var ipStr string
			if err := rows.Scan(&ipStr); err != nil {
				continue
			}
			if ip := net.ParseIP(strings.TrimSpace(ipStr)); ip != nil {
				if b := block24Of(ip); inScope(b) {
					covered[b] = struct{}{}
				}
			}
		}
	}

	// 2) 探索图正文
	if t.ExpID > 0 {
		rows2, err2 := m.pg.QueryContext(context.Background(),
			`SELECT payload::text FROM exploration_nodes
			  WHERE exploration_id = $1 AND kind IN ('fact','intent','finding')`, t.ExpID)
		if err2 == nil {
			defer rows2.Close()
			for rows2.Next() {
				var txt string
				if err := rows2.Scan(&txt); err != nil {
					continue
				}
				for _, s := range ipv4Pattern.FindAllString(txt, -1) {
					if ip := net.ParseIP(s); ip != nil {
						if b := block24Of(ip); inScope(b) {
							covered[b] = struct{}{}
						}
					}
				}
			}
		}
	}
	return covered
}

// ScopeCoverage 计算一个任务对声明目标段的覆盖情况（只读，供接口与收尾闸门共用）。
func (m *Manager) ScopeCoverage(t *Task) scopeCovState {
	st := scopeCovState{RequiredPct: scopeCoverageRequiredPct, MaxStale: scopeCoverageMaxStale}
	if t == nil {
		return st
	}
	blocks, totalIPs := scopeBlocks(t.Description)
	st.Declared = len(blocks)
	st.TotalIPs = totalIPs
	if len(blocks) == 0 {
		// 没声明段（自由文本任务）：不设门槛。
		st.Pct = 100
		st.Finished = true
		return st
	}
	covered := m.measureScope(t, blocks)
	st.Covered = len(covered)
	st.Pct = float64(st.Covered) * 100 / float64(len(blocks))
	missing := make([]string, 0, 20)
	for _, b := range blocks {
		if _, ok := covered[b]; ok {
			continue
		}
		if len(missing) < 20 {
			missing = append(missing, b+".0/24")
		}
	}
	st.Missing = missing
	st.Finished = st.Pct >= st.RequiredPct
	return st
}

// scopeGateKey 是每个任务"覆盖率增长停滞轮数"的持久化键。
func scopeGateKey(taskID string) string { return "scope_cov_state:" + taskID }

// ScopeGate 决定"planner 想收尾"时能不能真的收尾。
//
// 返回值 allow=true 表示放行（覆盖率达标，或已判定穷尽，或任务没声明段）。
// allow=false 时 note 是一句给 planner 看的话，会落成 fact 让它继续派活。
func (m *Manager) ScopeGate(t *Task) (allow bool, st scopeCovState, note string) {
	st = m.ScopeCoverage(t)
	if t == nil || st.Declared == 0 {
		return true, st, ""
	}
	if st.Finished {
		_ = m.pg.SetSetting(scopeGateKey(t.ID), fmt.Sprintf("%.2f|0", st.Pct))
		return true, st, ""
	}

	// 停滞轮数：本轮覆盖率相对上一轮有没有涨。
	prevPct, prevStale := -1.0, 0
	if v, ok, err := m.pg.GetSetting(scopeGateKey(t.ID)); err == nil && ok && v != "" {
		parts := strings.SplitN(v, "|", 2)
		if f, err := strconv.ParseFloat(parts[0], 64); err == nil {
			prevPct = f
		}
		if len(parts) == 2 {
			if n, err := strconv.Atoi(parts[1]); err == nil {
				prevStale = n
			}
		}
	}
	if prevPct >= 0 && st.Pct <= prevPct+0.001 {
		st.StaleRounds = prevStale + 1
	} else {
		st.StaleRounds = 0
	}
	_ = m.pg.SetSetting(scopeGateKey(t.ID), fmt.Sprintf("%.2f|%d", st.Pct, st.StaleRounds))

	if st.StaleRounds >= scopeCoverageMaxStale {
		st.Exhausted = true
		return true, st, ""
	}

	note = fmt.Sprintf(
		"【覆盖不足·禁止收尾】目标段共 %d 个 /24 块，目前只有 %d 块有证据（%.1f%%），"+
			"还差 %d 块。单个结果不算完成，必须把填写区的每一段都跑一遍。"+
			"请继续派意图补齐剩余段（示例未覆盖块：%s）。连续 %d 轮不再有新块才会按「已穷尽」放行，当前 %d 轮。",
		st.Declared, st.Covered, st.Pct, st.Declared-st.Covered,
		strings.Join(st.Missing, "、"), scopeCoverageMaxStale, st.StaleRounds)
	return false, st, note
}

// ensureScopeGoal 在覆盖不足时补一个目标节点，避免任务掉进"无 open 目标→自动 done"分支。
// 用 settings 标记只补一次，防止每轮堆积。
func (e *Engine) ensureScopeGoal(t *Task, note string) bool {
	key := "scope_goal_added:" + t.ID
	if e.m == nil || e.m.pg == nil {
		return false
	}
	if v, ok, err := e.m.pg.GetSetting(key); err == nil && ok && v == "1" {
		return false
	}
	if _, err := t.Store.AddNode(pgdb.KindGoal, map[string]any{"text": note}, 0, "open", "system", nil); err != nil {
		log.Printf("[scope] task %s 补覆盖目标失败: %v", t.ID, err)
		return false
	}
	_ = e.m.pg.SetSetting(key, "1")
	return true
}
