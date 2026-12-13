package server

// diagnostics.go —— 「系统自检」页面的后端。
//
// 新部署最容易卡在几件事上：数据库没连上、LLM 没配、出口代理没生效、
// 内置模板/Agent 没播种、任务压根没跑起来。这些信息平时分散在首页统计、
// 设置页、日志和容器日志里，排查时要在几个页面之间来回切，最后往往还是得
// 登到宿主机看 docker logs。
//
// 这里把它们聚合成一份「体检报告」：每项给出 ok / warn / fail 与一句人话说明，
// 前端只负责渲染。设计上守两条：
//   - 全部只读：体检不改动任何状态，运维随手点不担心副作用。
//   - 不依赖容器外资源：容器看不到宿主机磁盘、证书、cron，这些不在体检范围内，
//     页面明确写"需在宿主机确认"，而不是给一个看似通过的绿灯。

import (
	"context"
	"net/http"
	"runtime"
	"strconv"
	"time"

	pgdb "github.com/jishengkele/naxia/db"
)

// diagCheck 是一项体检结果。Status 只用三档，前端按颜色渲染。
type diagCheck struct {
	Key    string `json:"key"`
	Title  string `json:"title"`
	Status string `json:"status"` // ok | warn | fail
	Detail string `json:"detail"`
	// Hint 是"该怎么修"的一句话；ok 时为空。
	Hint string `json:"hint,omitempty"`
}

// diagReport 是整份体检报告。
type diagReport struct {
	Version   string         `json:"version"`
	GoVersion string         `json:"go_version"`
	OS        string         `json:"os"`
	Now       time.Time      `json:"now"`
	StartedAt time.Time      `json:"started_at"`
	UptimeSec int64          `json:"uptime_sec"`
	Checks    []diagCheck    `json:"checks"`
	Counts    map[string]int `json:"counts"`
}

var serverStartedAt = time.Now()

// diagWorst 把三档状态收敛成一个便于前端加总的值。
func diagWorst(checks []diagCheck) string {
	worst := "ok"
	for _, c := range checks {
		if c.Status == "fail" {
			return "fail"
		}
		if c.Status == "warn" {
			worst = "warn"
		}
	}
	return worst
}

func diagNum(n int64) string { return strconv.FormatInt(n, 10) }

// diagnostics 汇总一次体检。GET /api/diagnostics
//
// 刻意不做任何网络探测（代理连通性有独立的测试接口，那个会真的发包）；
// 这里只看"配置与数据是否就位"，保证毫秒级返回、随时可点。
func (s *Server) diagnostics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rep := diagReport{
		Version:   BuildVersion,
		GoVersion: runtime.Version(),
		OS:        runtime.GOOS + "/" + runtime.GOARCH,
		Now:       time.Now(),
		StartedAt: serverStartedAt,
		UptimeSec: int64(time.Since(serverStartedAt).Seconds()),
		Counts:    map[string]int{},
	}

	rep.Checks = append(rep.Checks, s.diagDatabase(ctx, rep.Counts))
	rep.Checks = append(rep.Checks, s.diagSeeds(ctx, rep.Counts)...)
	rep.Checks = append(rep.Checks, s.diagLLM())
	rep.Checks = append(rep.Checks, s.diagEgress())
	rep.Checks = append(rep.Checks, s.diagRuntime())
	rep.Checks = append(rep.Checks, s.diagTraffic())
	rep.Checks = append(rep.Checks, diagCheck{
		Key:    "host_side",
		Title:  "容器外项目（需宿主机确认）",
		Status: "ok",
		Detail: "数据库备份 cron、TLS 证书到期、宿主机磁盘余量不在容器视野内，请用运维脚本或面板外工具核对。",
	})

	writeJSON(w, 200, map[string]any{
		"overall": diagWorst(rep.Checks),
		"report":  rep,
	})
}

// diagTraffic reports how much the recording proxy holds against the retention
// cap. It is the one store without a natural ceiling, and it shares the disk with
// PostgreSQL, so "接近上限" is worth a warning before the disk is full.
func (s *Server) diagTraffic() diagCheck {
	tr := s.m.Traffic()
	if tr == nil {
		return diagCheck{Key: "traffic", Title: "流量库保留", Status: "ok",
			Detail: "流量捕获未启用，没有记录。"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := tr.Stats(ctx)
	if err != nil {
		return diagCheck{Key: "traffic", Title: "流量库保留", Status: "warn",
			Detail: "读取流量库统计失败：" + err.Error()}
	}
	mb := func(n int64) float64 { return float64(n) / 1048576 }
	detail := "当前 " + strconv.FormatInt(st.Exchanges, 10) + " 条 / " +
		strconv.FormatFloat(mb(st.TotalBytes), 'f', 1, 64) + " MB（索引 " +
		strconv.FormatFloat(mb(st.IndexBytes), 'f', 1, 64) + " + body " +
		strconv.FormatFloat(mb(st.BlobBytes), 'f', 1, 64) + "）；策略：保留 " +
		strconv.Itoa(st.Policy.Days) + " 天、上限 " +
		strconv.FormatFloat(mb(st.Policy.MaxBytes), 'f', 1, 64) + " MB、只存头主机 " +
		strconv.Itoa(len(st.Policy.HeadOnly)) + " 个"
	chk := diagCheck{Key: "traffic", Title: "流量库保留", Status: "ok", Detail: detail}
	if st.Policy.MaxBytes > 0 {
		switch {
		case st.TotalBytes > st.Policy.MaxBytes:
			chk.Status = "fail"
			chk.Hint = "已超上限，下一轮清理会从最旧的非任务主机开始删；可调小保留天数或调大上限。"
		case st.TotalBytes*100/st.Policy.MaxBytes >= 80:
			chk.Status = "warn"
			chk.Hint = "已接近上限；可在设置页调小保留天数或调大上限。"
		}
	}
	if st.Policy.Days == 0 && st.Policy.MaxBytes == 0 {
		chk.Status = "warn"
		chk.Hint = "保留天数与上限都关闭了，流量库会无限增长。"
	}
	return chk
}

// diagDatabase 测连通性与延迟，并顺手数一遍核心表。
func (s *Server) diagDatabase(ctx context.Context, counts map[string]int) diagCheck {
	d := s.m.PG()
	if d == nil {
		return diagCheck{Key: "database", Title: "数据库", Status: "fail",
			Detail: "数据库句柄为空", Hint: "检查 ARTEX_PG_DSN 与 postgres 容器状态"}
	}
	begin := time.Now()
	var one int
	err := d.QueryRowContext(ctx, `SELECT 1`).Scan(&one)
	latency := time.Since(begin)
	if err != nil {
		return diagCheck{Key: "database", Title: "数据库", Status: "fail",
			Detail: "连接失败：" + err.Error(), Hint: "确认 postgres 容器健康、DSN 与密码正确"}
	}

	var tables int
	_ = d.QueryRowContext(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_schema='public'`).Scan(&tables)
	counts["tables"] = tables

	for _, q := range []struct{ key, sql string }{
		{"tasks", `SELECT count(*) FROM tasks`},
		{"findings", `SELECT count(*) FROM findings`},
		{"agents", `SELECT count(*) FROM agents`},
		{"task_templates", `SELECT count(*) FROM task_templates`},
		{"llm_profiles", `SELECT count(*) FROM llm_profiles`},
	} {
		var n int
		if err := d.QueryRowContext(ctx, q.sql).Scan(&n); err != nil {
			return diagCheck{Key: "schema", Title: "数据库表结构", Status: "fail",
				Detail: "表 " + q.key + " 读取失败：" + err.Error(),
				Hint:   "数据库可能是旧版本 schema，重启一次让迁移跑完"}
		}
		counts[q.key] = n
	}

	st := "ok"
	detail := "连接正常，延迟 " + latency.Round(time.Millisecond).String() + "，" +
		diagNum(int64(tables)) + " 张表"
	if latency > 300*time.Millisecond {
		st = "warn"
		detail += "（偏慢：可能是数据库负载或跨网访问）"
	}
	return diagCheck{Key: "database", Title: "数据库", Status: st, Detail: detail}
}

// diagSeeds 检查内置 Agent / 模板 / 落地是否就位。
func (s *Server) diagSeeds(ctx context.Context, counts map[string]int) []diagCheck {
	out := make([]diagCheck, 0, 3)

	if n := counts["agents"]; n == 0 {
		out = append(out, diagCheck{Key: "agents", Title: "内置 Agent", Status: "fail",
			Detail: "一个 agent 都没有", Hint: "首次启动会播种内置 agent；被删需要重建数据库或手动恢复"})
	} else {
		out = append(out, diagCheck{Key: "agents", Title: "内置 Agent", Status: "ok",
			Detail: diagNum(int64(n)) + " 个"})
	}

	if n := counts["task_templates"]; n == 0 {
		out = append(out, diagCheck{Key: "task_templates", Title: "任务模板", Status: "warn",
			Detail: "没有可用模板，创建任务时要手写全部描述", Hint: "重启一次会按内置定义补种"})
	} else {
		out = append(out, diagCheck{Key: "task_templates", Title: "任务模板", Status: "ok",
			Detail: diagNum(int64(n)) + " 个"})
	}

	d := s.m.PG()
	if d == nil {
		return out
	}
	var landings int
	if err := d.QueryRowContext(ctx, `SELECT count(*) FROM landings`).Scan(&landings); err != nil {
		out = append(out, diagCheck{Key: "landings", Title: "多落地", Status: "warn",
			Detail: "landings 表读取失败：" + err.Error(), Hint: "schema 不完整，重启让迁移补齐"})
		return out
	}
	counts["landings"] = landings
	st, detail := "ok", diagNum(int64(landings))+" 条落地"
	if landings == 0 {
		st = "warn"
		detail = "尚未配置落地节点；强制代理模式下任务会被拒绝启动"
	}
	out = append(out, diagCheck{Key: "landings", Title: "多落地", Status: st, Detail: detail})
	return out
}

// diagLLM 看模型是否可用。没有配置时引擎会 idle，任务根本不动。
func (s *Server) diagLLM() diagCheck {
	if s.engine == nil {
		return diagCheck{Key: "llm", Title: "LLM 配置", Status: "fail",
			Detail: "引擎未初始化", Hint: "查看启动日志里 [engine] 相关行"}
	}
	if !s.engine.Ready() {
		return diagCheck{Key: "llm", Title: "LLM 配置", Status: "fail",
			Detail: "没有可用的 LLM 配置，引擎处于 idle", Hint: "系统 → LLM 新增 profile 并激活"}
	}
	detail := "已就绪"
	if s.m.LLMPoolEnabled() {
		detail += "；故障转移（轮询）已开启"
	}
	return diagCheck{Key: "llm", Title: "LLM 配置", Status: "ok", Detail: detail}
}

// diagEgress 汇总出口策略。只看配置，不发包（发包的连通性测试在设置页单独提供）。
func (s *Server) diagEgress() diagCheck {
	mode := s.m.EgressMode()
	proxy := s.m.EffectiveProxy(pgdb.PurposeGeneral)
	hasProxy := proxy != ""
	capture := s.m.TrafficEnabled()

	switch mode {
	case "force_proxy":
		if !hasProxy {
			return diagCheck{Key: "egress", Title: "出口策略", Status: "fail",
				Detail: "强制代理模式下没有任何可用落地/全局代理",
				Hint:   "配置落地节点或填全局代理，否则任务会被拒绝启动"}
		}
		detail := "强制代理 → " + maskProxyAddress(proxy)
		if capture {
			detail += "；流量录制开启（Agent 走本地 MITM，上游经该代理）"
		}
		return diagCheck{Key: "egress", Title: "出口策略", Status: "ok", Detail: detail}
	case "direct":
		return diagCheck{Key: "egress", Title: "出口策略", Status: "warn",
			Detail: "强制直连：目标流量从本机 IP 出去",
			Hint:   "渗透场景通常应改用 force_proxy，避免暴露宿主出口 IP"}
	default:
		if !hasProxy {
			return diagCheck{Key: "egress", Title: "出口策略", Status: "warn",
				Detail: "代理优先但未配置代理，实际会直连", Hint: "填代理后切到 force_proxy"}
		}
		return diagCheck{Key: "egress", Title: "出口策略", Status: "warn",
			Detail: "代理优先 → " + maskProxyAddress(proxy) + "（代理不可用时会回落直连）",
			Hint:   "对泄漏敏感的场景建议切到 force_proxy"}
	}
}

// diagRuntime 看运行时健康度：goroutine 与内存有没有异常堆积。
func (s *Server) diagRuntime() diagCheck {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	goroutines := runtime.NumGoroutine()
	mem := ms.Sys / (1 << 20)

	st := "ok"
	detail := diagNum(int64(goroutines)) + " goroutine，占用 " + diagNum(int64(mem)) + " MB"
	if goroutines > 2000 {
		st = "warn"
		detail += "（goroutine 偏多，留意是否有连接或任务未回收）"
	}
	return diagCheck{Key: "runtime", Title: "运行时", Status: st, Detail: detail}
}
