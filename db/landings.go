package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// 多落地（landing node）模型。
//
// 背景：平台原来只有一个 global_proxy。实践里的问题是它不是"一个代理"那么
// 简单——一台落地机可能同时提供 SOCKS5 和 HTTP 入口、出口 IP 不同、用途也不
// 同（有的专门跑扫描、有的专门跑 LLM、有的留给浏览器），而且任何单点挂掉都会
// 让整条链路停摆。所以这里把"落地"提升为一等对象：一条记录 = 一个可独立选用
// 的出口，带用途标签、优先级与健康状态。
//
// 关键约束：一条 landing 可以被多个用途复用；用途（purpose）是选择出口的依据，
// 不是落地本身的属性。真正决定"这次请求从哪个 IP 出去"的是 (用途 → 落地) 的
// 绑定关系，见 landing_routes。

// Landing 是一个落地出口的配置与运行状态。
type Landing struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	ProxyURL string `json:"proxy_url"` // http/https/socks5，可带 user:pass
	// ExitIP 是该落地在外部看到的出口 IP。由探测写入，用于判断"这条链路是否
	// 真的换了一个 IP"，也是判断节点是否为 platform_relayed 的基线。
	ExitIP string `json:"exit_ip"`
	// Enabled=false 时任何用途都不会选中它（保留配置但停用）。
	Enabled bool `json:"enabled"`
	// Priority 越小越先用；同优先级按 id 升序，保证选择结果稳定可复现。
	Priority int `json:"priority"`
	// Weight 供将来做加权分流；当前实现按 priority 顺序选择，权重保留字段。
	Weight int `json:"weight"`
	// Purposes 是这条落地被允许承担的用途标签。
	Purposes []string `json:"purposes"`
	// 健康状态（探测结果，不参与手工编辑）。
	Healthy      bool       `json:"healthy"`
	HealthError  string     `json:"health_error"`
	LastProbeAt  *time.Time `json:"last_probe_at"`
	LastLatencyM int        `json:"last_latency_ms"`

	Remark    string    `json:"remark"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// 用途常量。新增用途时必须同时在 landingPurposeLabels 登记中文名，
// 否则前端会显示原始 key。
const (
	// PurposeGeneral 是默认用途：所有未特别指派的出站流量。
	PurposeGeneral = "general"
	// PurposeScan 扫描/爆破一类的重流量，通常要挑不易被封的出口。
	PurposeScan = "scan"
	// PurposeLLM 模型调用，要求稳定与低延迟，且常需要与目标流量分开计费。
	PurposeLLM = "llm"
	// PurposeBrowser 浏览器 MCP / 带 JS 的抓取。
	PurposeBrowser = "browser"
	// PurposeSearch 联网搜索后端。
	PurposeSearch = "search"
	// PurposeUpdate 自更新下载。
	PurposeUpdate = "update"
)

// LandingPurposeLabels 是用途 → 中文说明，前后端共用同一份语义。
var LandingPurposeLabels = map[string]string{
	PurposeGeneral: "通用出站",
	PurposeScan:    "扫描与探测",
	PurposeLLM:     "模型调用",
	PurposeBrowser: "浏览器抓取",
	PurposeSearch:  "联网搜索",
	PurposeUpdate:  "自更新下载",
}

// landingPurposes 是全部合法用途，顺序即前端展示顺序。
var landingPurposes = []string{
	PurposeGeneral, PurposeScan, PurposeLLM, PurposeBrowser, PurposeSearch, PurposeUpdate,
}

// NormalizeLandingPurposes 校验并去重用途列表；未知用途直接报错，
// 免得写入一个永远不会被选中的标签。
func NormalizeLandingPurposes(in []string) ([]string, error) {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		p := strings.TrimSpace(strings.ToLower(raw))
		if p == "" {
			continue
		}
		if _, ok := LandingPurposeLabels[p]; !ok {
			return nil, fmt.Errorf("未知的落地用途 %q", raw)
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	if len(out) == 0 {
		out = []string{PurposeGeneral}
	}
	return out, nil
}

const landingCols = `id, name, proxy_url, COALESCE(exit_ip,''), enabled, priority, weight,
	 purposes, healthy, COALESCE(health_error,''), last_probe_at, COALESCE(last_latency_ms,0),
	 COALESCE(remark,''), created_at, updated_at`

func scanLanding(row interface{ Scan(...any) error }) (Landing, error) {
	var l Landing
	var purposesRaw []byte
	if err := row.Scan(&l.ID, &l.Name, &l.ProxyURL, &l.ExitIP, &l.Enabled, &l.Priority, &l.Weight,
		&purposesRaw, &l.Healthy, &l.HealthError, &l.LastProbeAt, &l.LastLatencyM,
		&l.Remark, &l.CreatedAt, &l.UpdatedAt); err != nil {
		return l, err
	}
	l.Purposes = []string{}
	if len(purposesRaw) > 0 {
		if err := json.Unmarshal(purposesRaw, &l.Purposes); err != nil {
			return l, err
		}
	}
	return l, nil
}

// ListLandings 返回全部落地，按 priority、id 升序（即选择顺序）。
func (d *DB) ListLandings() ([]*Landing, error) {
	rows, err := d.Query(`SELECT ` + landingCols + ` FROM landings ORDER BY priority, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Landing{}
	for rows.Next() {
		l, err := scanLanding(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, &l)
	}
	return out, rows.Err()
}

// GetLanding 返回单条落地；不存在时返回 nil。
func (d *DB) GetLanding(id int64) (*Landing, error) {
	l, err := scanLanding(d.QueryRow(`SELECT `+landingCols+` FROM landings WHERE id=$1`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &l, nil
}

// LandingInput 是写入一条落地的入参（已归一化前）。
type LandingInput struct {
	Name     string
	ProxyURL string
	Enabled  bool
	Priority int
	Weight   int
	Purposes []string
	Remark   string
}

func normalizeLandingInput(in LandingInput) (LandingInput, []byte, error) {
	in.Name = strings.TrimSpace(in.Name)
	in.ProxyURL = strings.TrimSpace(in.ProxyURL)
	in.Remark = strings.TrimSpace(in.Remark)
	if in.Name == "" {
		return in, nil, fmt.Errorf("落地名称不能为空")
	}
	if in.ProxyURL == "" {
		return in, nil, fmt.Errorf("落地代理地址不能为空")
	}
	purposes, err := NormalizeLandingPurposes(in.Purposes)
	if err != nil {
		return in, nil, err
	}
	in.Purposes = purposes
	if in.Weight <= 0 {
		in.Weight = 1
	}
	raw, err := json.Marshal(purposes)
	if err != nil {
		return in, nil, err
	}
	return in, raw, nil
}

// CreateLanding 新增一条落地。
func (d *DB) CreateLanding(in LandingInput) (*Landing, error) {
	in, purposesRaw, err := normalizeLandingInput(in)
	if err != nil {
		return nil, err
	}
	l, err := scanLanding(d.QueryRow(`
INSERT INTO landings(name, proxy_url, enabled, priority, weight, purposes, remark)
VALUES ($1,$2,$3,$4,$5,$6,$7)
RETURNING `+landingCols,
		in.Name, in.ProxyURL, in.Enabled, in.Priority, in.Weight, purposesRaw, in.Remark))
	if err != nil {
		return nil, err
	}
	return &l, nil
}

// UpdateLanding 覆盖可编辑字段。健康状态与出口 IP 由探测维护，不在这里改。
func (d *DB) UpdateLanding(id int64, in LandingInput) (*Landing, error) {
	in, purposesRaw, err := normalizeLandingInput(in)
	if err != nil {
		return nil, err
	}
	l, err := scanLanding(d.QueryRow(`
UPDATE landings SET name=$2, proxy_url=$3, enabled=$4, priority=$5, weight=$6,
       purposes=$7, remark=$8, updated_at=now()
WHERE id=$1
RETURNING `+landingCols,
		id, in.Name, in.ProxyURL, in.Enabled, in.Priority, in.Weight, purposesRaw, in.Remark))
	if err == sql.ErrNoRows {
		return nil, ErrLandingNotFound
	}
	if err != nil {
		return nil, err
	}
	return &l, nil
}

// DeleteLanding 删除一条落地，并清掉指向它的用途绑定（FK 级联已保证，
// 这里显式说明以免读者以为绑定会残留）。
func (d *DB) DeleteLanding(id int64) (bool, error) {
	res, err := d.Exec(`DELETE FROM landings WHERE id=$1`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

var (
	ErrLandingNotFound = errors.New("landing not found")
	ErrLandingNoRoute  = errors.New("no landing assigned to this purpose")
)

// RecordLandingProbe 写入一次探测结果：出口 IP、健康、延迟、失败原因。
func (d *DB) RecordLandingProbe(id int64, exitIP string, healthy bool, latencyMS int, probeErr string) error {
	_, err := d.Exec(`
UPDATE landings SET exit_ip=NULLIF($2,''), healthy=$3, last_latency_ms=$4,
       health_error=$5, last_probe_at=now(), updated_at=now()
WHERE id=$1`, id, strings.TrimSpace(exitIP), healthy, latencyMS, probeErr)
	return err
}

// --- 用途 → 落地 绑定 ------------------------------------------------------
//
// landing_routes 把"哪种流量该从哪个落地出去"独立成一张表，而不是把用途写死
// 在某条落地记录上。这样同一条落地可以被多个用途共用，而某个用途也能按
// priority 顺序在多个落地之间故障转移。

// LandingRoute 是一条"用途 → 落地"绑定。
type LandingRoute struct {
	Purpose   string    `json:"purpose"`
	LandingID int64     `json:"landing_id"`
	Priority  int       `json:"priority"`
	Enabled   bool      `json:"enabled"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ListLandingRoutes 返回全部绑定，按用途与优先级排序。
func (d *DB) ListLandingRoutes() ([]*LandingRoute, error) {
	rows, err := d.Query(`
SELECT purpose, landing_id, priority, enabled, updated_at
FROM landing_routes ORDER BY purpose, priority, landing_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*LandingRoute{}
	for rows.Next() {
		var r LandingRoute
		if err := rows.Scan(&r.Purpose, &r.LandingID, &r.Priority, &r.Enabled, &r.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, &r)
	}
	return out, rows.Err()
}

// SetLandingRoute 写入/更新一条用途绑定。
func (d *DB) SetLandingRoute(purpose string, landingID int64, priority int, enabled bool) error {
	purpose = strings.TrimSpace(strings.ToLower(purpose))
	if _, ok := LandingPurposeLabels[purpose]; !ok {
		return fmt.Errorf("未知的落地用途 %q", purpose)
	}
	_, err := d.Exec(`
INSERT INTO landing_routes(purpose, landing_id, priority, enabled)
VALUES ($1,$2,$3,$4)
ON CONFLICT (purpose, landing_id)
DO UPDATE SET priority=EXCLUDED.priority, enabled=EXCLUDED.enabled, updated_at=now()`,
		purpose, landingID, priority, enabled)
	return err
}

// DeleteLandingRoute 解除一条用途绑定。
func (d *DB) DeleteLandingRoute(purpose string, landingID int64) (bool, error) {
	res, err := d.Exec(`DELETE FROM landing_routes WHERE purpose=$1 AND landing_id=$2`,
		strings.TrimSpace(strings.ToLower(purpose)), landingID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ClearLandingPurpose 把一个用途的全部绑定换成一个新集合（前端"保存用途方案"
// 的语义：整体替换，而不是逐条增删）。
func (d *DB) ClearLandingPurpose(purpose string) error {
	_, err := d.Exec(`DELETE FROM landing_routes WHERE purpose=$1`,
		strings.TrimSpace(strings.ToLower(purpose)))
	return err
}
