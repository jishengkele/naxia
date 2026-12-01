package server

// landings_api.go —— 多落地的 HTTP 接口。
//
// 与 settings 的关系：global_proxy 仍然保留为"没有配置任何落地时的回退"，
// 这样老部署升级后行为不变。一旦这里配了落地并绑定了用途，选路就以落地为准
// （见 Manager.EffectiveProxy）。两者不是互斥的，而是有明确的优先级：
// 专用落地 → general 落地 → global_proxy。

import (
	"errors"
	"net/http"
	"strings"

	pgdb "github.com/jishengkele/naxia/db"
	"github.com/jishengkele/naxia/traffic"
)

// landingPayload 是创建/更新一条落地的请求体。
//
// Enabled 用指针：省略表示"不改"，显式 false 表示停用——否则前端只想改名字
// 时会把 enabled 一起清零。
type landingPayload struct {
	Name     *string   `json:"name"`
	ProxyURL *string   `json:"proxy_url"`
	Enabled  *bool     `json:"enabled"`
	Priority *int      `json:"priority"`
	Weight   *int      `json:"weight"`
	Purposes *[]string `json:"purposes"`
	Remark   *string   `json:"remark"`
}

// listLandings 返回全部落地（含运行态、用途绑定、当前生效的用途）。
func (s *Server) listLandings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{
		"landings": s.m.LandingsView(),
		"purposes": landingPurposesMeta(),
	})
}

// landingPurposesMeta 把用途 key 与中文名一起给出，前端不必内建一份映射。
func landingPurposesMeta() []map[string]string {
	keys := landingPurposes()
	out := make([]map[string]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, map[string]string{"key": k, "label": pgdb.LandingPurposeLabels[k]})
	}
	return out
}

// listLandingPurposes 只返回用途目录（前端建表单用）。
func (s *Server) listLandingPurposes(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"purposes": landingPurposesMeta()})
}

// createLanding 新增一条落地。新建的落地 healthy=false，必须探测通过后才会
// 被选路选中——避免把一个从未验证过的地址直接塞进流量链路。
func (s *Server) createLanding(w http.ResponseWriter, r *http.Request) {
	var req landingPayload
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, "请求体解析失败: "+err.Error())
		return
	}
	in := pgdb.LandingInput{
		Name:     strOr(req.Name, ""),
		ProxyURL: strOr(req.ProxyURL, ""),
		Enabled:  boolOr(req.Enabled, true),
		Priority: intOr(req.Priority, 100),
		Weight:   intOr(req.Weight, 1),
		Purposes: sliceOr(req.Purposes),
		Remark:   strOr(req.Remark, ""),
	}
	if _, err := traffic.ValidateProxyURL(in.ProxyURL); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	l, err := s.m.pg.CreateLanding(in)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := s.m.LoadLandings(); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.m.applyEgressPolicy()
	writeJSON(w, 200, map[string]any{"landing": l})
}

// updateLanding 修改一条落地。省略的字段保持原值。
func (s *Server) updateLanding(w http.ResponseWriter, r *http.Request) {
	id, ok := landingID(w, r)
	if !ok {
		return
	}
	cur, err := s.m.pg.GetLanding(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if cur == nil {
		writeErr(w, 404, "落地不存在")
		return
	}
	var req landingPayload
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, "请求体解析失败: "+err.Error())
		return
	}
	in := pgdb.LandingInput{
		Name:     strOr(req.Name, cur.Name),
		ProxyURL: strOr(req.ProxyURL, cur.ProxyURL),
		Enabled:  boolOr(req.Enabled, cur.Enabled),
		Priority: intOr(req.Priority, cur.Priority),
		Weight:   intOr(req.Weight, cur.Weight),
		Purposes: cur.Purposes,
		Remark:   strOr(req.Remark, cur.Remark),
	}
	if req.Purposes != nil {
		in.Purposes = *req.Purposes
	}
	if _, err := traffic.ValidateProxyURL(in.ProxyURL); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	l, err := s.m.pg.UpdateLanding(id, in)
	if err != nil {
		if errors.Is(err, pgdb.ErrLandingNotFound) {
			writeErr(w, 404, "落地不存在")
			return
		}
		writeErr(w, 400, err.Error())
		return
	}
	if err := s.m.LoadLandings(); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.m.applyEgressPolicy()
	writeJSON(w, 200, map[string]any{"landing": l})
}

// deleteLanding 删除一条落地（用途绑定随 FK 级联清除）。
func (s *Server) deleteLanding(w http.ResponseWriter, r *http.Request) {
	id, ok := landingID(w, r)
	if !ok {
		return
	}
	removed, err := s.m.pg.DeleteLanding(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if !removed {
		writeErr(w, 404, "落地不存在")
		return
	}
	if err := s.m.LoadLandings(); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.m.applyEgressPolicy()
	writeJSON(w, 200, map[string]any{"deleted": true})
}

// probeLandingHandler 实测单条落地并写回出口 IP / 健康状态。
func (s *Server) probeLandingHandler(w http.ResponseWriter, r *http.Request) {
	id, ok := landingID(w, r)
	if !ok {
		return
	}
	l, err := s.m.ProbeLanding(id)
	if err != nil {
		if errors.Is(err, pgdb.ErrLandingNotFound) {
			writeErr(w, 404, "落地不存在")
			return
		}
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"landing": l})
}

// probeAllLandingsHandler 并发探测全部落地。
func (s *Server) probeAllLandingsHandler(w http.ResponseWriter, r *http.Request) {
	results := s.m.ProbeAllLandings()
	writeJSON(w, 200, map[string]any{
		"results":  results,
		"landings": s.m.LandingsView(),
	})
}

// saveLandingRoutes 整体替换某一用途的绑定方案。
//
// 语义是"这个用途当前应该按什么顺序用哪些落地"：先清空该用途的旧绑定，再按
// 请求里的顺序写入（数组下标即优先级）。这样前端拖拽排序后一次提交即可，
// 不需要逐条 diff。
func (s *Server) saveLandingRoutes(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Purpose   string  `json:"purpose"`
		LandingID []int64 `json:"landing_ids"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, "请求体解析失败: "+err.Error())
		return
	}
	purpose := strings.TrimSpace(strings.ToLower(req.Purpose))
	if _, ok := pgdb.LandingPurposeLabels[purpose]; !ok {
		writeErr(w, 400, "未知的落地用途: "+req.Purpose)
		return
	}
	if err := s.m.pg.ClearLandingPurpose(purpose); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	for i, id := range req.LandingID {
		// priority 从 10 起、步长 10，留出插入余量，避免以后加一条就要重排全部。
		if err := s.m.pg.SetLandingRoute(purpose, id, 10*(i+1), true); err != nil {
			writeErr(w, 400, err.Error())
			return
		}
	}
	if err := s.m.LoadLandings(); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.m.applyEgressPolicy()
	writeJSON(w, 200, map[string]any{
		"purpose":  purpose,
		"landings": s.m.LandingsView(),
	})
}

// --- 小工具 -------------------------------------------------------------

func strOr(p *string, def string) string {
	if p == nil {
		return def
	}
	return strings.TrimSpace(*p)
}

func boolOr(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

func intOr(p *int, def int) int {
	if p == nil {
		return def
	}
	return *p
}

func sliceOr(p *[]string) []string {
	if p == nil {
		return nil
	}
	return *p
}

// landingID 解析 /{id} 路径参数；失败时已写出 400。
func landingID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "无效的 id")
		return 0, false
	}
	return id, true
}
