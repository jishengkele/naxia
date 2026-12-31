package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	actool "github.com/Autumn-27/norma/tool"
	"github.com/jishengkele/naxia/agent"
	pgdb "github.com/jishengkele/naxia/db"
	"github.com/jishengkele/naxia/enrich"
	"github.com/jishengkele/naxia/guard"
	"github.com/jishengkele/naxia/intercept"
	"github.com/jishengkele/naxia/taskproc"
	"github.com/jishengkele/naxia/traffic"
)

// Task is one engagement: a description + goal + its own exploration store,
// sharing the process-wide asset store. ID is the PG task id as a string; ExpID
// is the exploration the task owns.
type Task struct {
	ID           string `json:"id"`
	ExpID        int64  `json:"exploration_id"`
	Remark       string `json:"remark"`
	Name         string `json:"name"` // 可选任务名称;空=未命名
	CategoryID   *int64 `json:"category_id,omitempty"`
	CategoryName string `json:"category_name,omitempty"`
	PinnedAt     int64  `json:"pinned_at,omitempty"`
	Description  string `json:"description"`
	Goal         string `json:"goal"`
	CreatedAt    int64  `json:"created_at"`
	CompletedAt  int64  `json:"completed_at,omitempty"` // 进入终态的 unix 秒;0=未完成
	Paused       bool   `json:"paused"`
	Queued       bool   `json:"queued"` // 因并发上限被挂起、等待空位自动启动;true=尚未开跑
	// QueuedAt is an internal Unix-nanosecond ordering key. It is deliberately
	// finer than CreatedAt so several tasks enqueued in the same second retain
	// their real FIFO order.
	QueuedAt           int64   `json:"queued_at,omitempty"`
	QueueMode          string  `json:"queue_mode,omitempty"`
	ParentRef          string  `json:"parent_ref,omitempty"`     // 父任务 id(编排 spawn 记录)
	LLMProfileID       *int64  `json:"llm_profile_id,omitempty"` // 指定运行本任务 planner/worker 的 LLM 配置;nil=用全局激活配置
	LLMProfileIDs      []int64 `json:"llm_profile_ids,omitempty"`
	ActiveLLMProfileID *int64  `json:"active_llm_profile_id,omitempty"`
	LLMChainRevision   int64   `json:"-"`
	LLMFailoverState   string  `json:"llm_failover_state,omitempty"`
	LLMFailoverReason  string  `json:"llm_failover_reason,omitempty"`
	SourceTaskIDs      []int64 `json:"source_task_ids,omitempty"`
	CompanyIDs         []int64 `json:"company_ids,omitempty"`
	Status             string  `json:"status"` // persisted lifecycle status (done/failed/timeout 为终态；空/其它则由运行态推导)
	// 任务级超时(见 docs/任务级超时与收尾设计.md)。DeadlineAt/FirstRunAt 为 unix 秒,0=未设/未运行。
	TimeoutSeconds       int                    `json:"timeout_seconds"`
	PlanHeartbeatSeconds int                    `json:"plan_heartbeat_seconds"` // planner 心跳触发间隔(秒)
	CoverageEnabled      bool                   `json:"coverage_enabled"`       // 资产覆盖度功能开关(创建时定,默认开)
	WorkerCount          int                    `json:"worker_count"`           // 本任务 Worker 数;0=用全局默认
	FirstRunAt           int64                  `json:"first_run_at,omitempty"`
	DeadlineAt           int64                  `json:"deadline_at,omitempty"`
	ActiveRunSeconds     int64                  `json:"active_run_seconds"`
	RunSegmentStartedAt  int64                  `json:"run_segment_started_at,omitempty"`
	Store                *pgdb.ExplorationStore `json:"-"`
	Guard                *guard.Guard           `json:"-"`
	notify               chan struct{}
	lifecycleMu          sync.RWMutex
	llmMu                sync.RWMutex

	// pendingTriggers accumulates the concrete changes (worker done / finding) that
	// fired planning rounds since the last one consumed them. The debounce coalesces
	// a burst into one round, so several may pile up before drainTriggers() clears them.
	trigMu          sync.Mutex
	pendingTriggers []agent.TriggerEvent
}

// taskLifecycleState is an internally consistent view of the mutable task
// lifecycle and inherited-scope context. Callers must use lifecycleSnapshot and
// updateLifecycle instead of reading or writing the corresponding Task fields
// directly after the task has been published by Manager.
type taskLifecycleState struct {
	Name                string
	Remark              string
	PinnedAt            int64
	Status              string
	Paused              bool
	Queued              bool
	QueuedAt            int64
	QueueMode           string
	CompletedAt         int64
	FirstRunAt          int64
	DeadlineAt          int64
	ActiveRunSeconds    int64
	RunSegmentStartedAt int64
	SourceTaskIDs       []int64
	CompanyIDs          []int64
	CategoryID          *int64
	CategoryName        string
}

func (t *Task) lifecycleSnapshot() taskLifecycleState {
	if t == nil {
		return taskLifecycleState{}
	}
	t.lifecycleMu.RLock()
	defer t.lifecycleMu.RUnlock()
	return t.lifecycleSnapshotLocked()
}

func (t *Task) lifecycleSnapshotLocked() taskLifecycleState {
	return taskLifecycleState{
		Name:                t.Name,
		Remark:              t.Remark,
		PinnedAt:            t.PinnedAt,
		Status:              t.Status,
		Paused:              t.Paused,
		Queued:              t.Queued,
		QueuedAt:            t.QueuedAt,
		QueueMode:           t.QueueMode,
		CompletedAt:         t.CompletedAt,
		FirstRunAt:          t.FirstRunAt,
		DeadlineAt:          t.DeadlineAt,
		ActiveRunSeconds:    t.ActiveRunSeconds,
		RunSegmentStartedAt: t.RunSegmentStartedAt,
		SourceTaskIDs:       append([]int64(nil), t.SourceTaskIDs...),
		CompanyIDs:          append([]int64(nil), t.CompanyIDs...),
		CategoryID:          cloneInt64Ptr(t.CategoryID),
		CategoryName:        t.CategoryName,
	}
}

func (t *Task) updateLifecycle(update func(*taskLifecycleState)) {
	if t == nil || update == nil {
		return
	}
	t.lifecycleMu.Lock()
	state := t.lifecycleSnapshotLocked()
	update(&state)
	t.Name = state.Name
	t.Remark = state.Remark
	t.PinnedAt = state.PinnedAt
	t.Status = state.Status
	t.Paused = state.Paused
	t.Queued = state.Queued
	t.QueuedAt = state.QueuedAt
	t.QueueMode = state.QueueMode
	t.CompletedAt = state.CompletedAt
	t.FirstRunAt = state.FirstRunAt
	t.DeadlineAt = state.DeadlineAt
	t.ActiveRunSeconds = state.ActiveRunSeconds
	t.RunSegmentStartedAt = state.RunSegmentStartedAt
	t.SourceTaskIDs = append(t.SourceTaskIDs[:0], state.SourceTaskIDs...)
	t.CompanyIDs = append(t.CompanyIDs[:0], state.CompanyIDs...)
	t.CategoryID = cloneInt64Ptr(state.CategoryID)
	t.CategoryName = state.CategoryName
	t.lifecycleMu.Unlock()
}

type taskLLMState struct {
	ProfileID      *int64
	ProfileIDs     []int64
	ActiveID       *int64
	ChainRevision  int64
	FailoverState  string
	FailoverReason string
}

func cloneInt64Ptr(value *int64) *int64 {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func (t *Task) llmStateSnapshot() taskLLMState {
	t.llmMu.RLock()
	defer t.llmMu.RUnlock()
	return taskLLMState{
		ProfileID:      cloneInt64Ptr(t.LLMProfileID),
		ProfileIDs:     append(make([]int64, 0, len(t.LLMProfileIDs)), t.LLMProfileIDs...),
		ActiveID:       cloneInt64Ptr(t.ActiveLLMProfileID),
		ChainRevision:  t.LLMChainRevision,
		FailoverState:  t.LLMFailoverState,
		FailoverReason: t.LLMFailoverReason,
	}
}

func (t *Task) setLLMState(profileID, activeID *int64, profileIDs []int64, revision int64, state, reason string) bool {
	t.llmMu.Lock()
	defer t.llmMu.Unlock()
	if revision < t.LLMChainRevision {
		return false
	}
	t.LLMProfileID = cloneInt64Ptr(profileID)
	t.ActiveLLMProfileID = cloneInt64Ptr(activeID)
	t.LLMProfileIDs = append(t.LLMProfileIDs[:0], profileIDs...)
	t.LLMChainRevision = revision
	t.LLMFailoverState = state
	t.LLMFailoverReason = reason
	return true
}

// DeleteTaskOptions controls cleanup of data stored outside the task's own
// exploration graph. All options default to false for backward compatibility.
type DeleteTaskOptions struct {
	deleteJob        string // set only by the durable worker, never by JSON
	DeleteAssets     bool   `json:"delete_assets"`
	DeleteTraffic    bool   `json:"delete_traffic"`
	DeleteFiles      bool   `json:"delete_files"`
	DeleteFindings   bool   `json:"delete_findings"`
	DeleteLLMRecords bool   `json:"delete_llm_records"`
}

// DeleteTaskResult makes destructive cleanup auditable to API callers.
type DeleteTaskResult struct {
	Deleted           string `json:"deleted"`
	AssetsDeleted     int64  `json:"assets_deleted"`
	AssetsDetached    int64  `json:"assets_detached"`
	TrafficDeleted    int64  `json:"traffic_deleted"`
	FilesDeleted      bool   `json:"files_deleted"`
	FindingsDeleted   int64  `json:"findings_deleted"`
	LLMRecordsDeleted int64  `json:"llm_records_deleted"`
	CleanupWarning    string `json:"cleanup_warning,omitempty"`
}

// Manager owns the PostgreSQL data source (asset graph + every task's exploration
// graph + config) and the in-memory set of task handles.
type Manager struct {
	dir         string
	pg          *pgdb.DB
	assets      *pgdb.AssetStore
	traffic     *traffic.Traffic       // process-wide recording proxy (may be nil)
	enrich      *enrich.Engine         // engine-side asset auto-completion (DNS/HTTP)
	interceptor *intercept.Interceptor // user-configured tool-call interception rules

	companyMu sync.Mutex // serializes task/company-scope commits with live handle registration
	// taskStateMu preserves commit order between PostgreSQL lifecycle writes and
	// their in-memory mirrors. lifecycleMu makes snapshots race-free, but without
	// this outer write lock an older request could commit first and publish last.
	taskStateMu sync.Mutex
	mu          sync.RWMutex
	tasks       map[string]*Task
	active      string
	trafficOn   bool // 流量捕获开关（默认关；settings.traffic_capture）
	llmRecOn    bool // LLM 录制开关（默认关；settings.llm_record）
	// 联网搜索（默认关）：Tavily/Exa 多 Key 池按轮询 + ddgs 兜底，
	// webSearchPool 持有跨会话共享的 Key 状态/冷却/缓存。
	// webSearchProxy 是独立出口代理(http/https/socks5)，与记录流量的 MITM 代理无关。
	webSearchOn         bool
	webSearchTavilyKeys []string
	webSearchExaKeys    []string
	webSearchProxy      string
	webSearchPool       *agent.WebSearchPool
	// globalProxy is the configured egress proxy. Its effective behavior is
	// controlled by egressMode. See ProxyAddr.
	globalProxy string
	egressMode  string
	// egressFw is the network-layer enforcement of force_proxy: an iptables
	// allowlist that rejects every outbound packet that is not the landing proxy,
	// the database, the LLM endpoint or DNS. Without it force_proxy is advisory.
	egressFw *EgressFirewall
	// trafficStop ends the retention loop; trafficStopOnce keeps Close idempotent.
	trafficStop     chan struct{}
	trafficStopOnce sync.Once
	// proxies 是全局代理的多节点池（见 proxy_pool.go）。m.globalProxy 保持"当前
	// 生效的那一条"，历史调用点（防火墙、agent 环境变量、自检）无需改动。
	proxies proxyPool
}

// Settings keys the UI toggles at runtime.
const (
	settingTrafficCapture      = "traffic_capture"
	settingAgentTrafficBinding = "agent_traffic_binding"
	settingWebSearchOn         = "web_search_enabled"
	settingWebSearchBackend    = "web_search_backend"
	settingBraveKey            = "brave_search_api_key"
	settingTavilyKey           = "tavily_search_api_key"
	settingWebSearchTavilyKeys = "tavily_search_api_keys"
	settingWebSearchExaKeys    = "exa_search_api_keys"
	settingWebSearchProxy      = "web_search_proxy"
	// settingGlobalProxy is the global egress proxy for all target traffic
	// (http/https/socks5). Empty = direct. Distinct from web_search_proxy (which
	// only routes the search backend) and the per-profile LLM proxy.
	settingGlobalProxy  = "global_proxy"
	settingEgressMode   = "egress_mode"
	settingShowEgressIP = "show_egress_ip"
	settingWorkers      = "workers"
	settingWorkerPools  = "worker_pools"
	settingLLMRecord    = "llm_record"
	// LLM 轮询(故障转移)。默认关闭——开启后走「全局激活配置」的 agent 在当前配置
	// 不可用(余额不足/key 失效/限流/服务异常)时自动切到下一个配置。
	// settingLLMPoolBindFallback 仅在轮询开启时有意义:默认关闭,即 agent/任务显式
	// 绑定了某个配置就只用它、失败即失败;开启后绑定的配置失败也会回落到轮询链。
	settingLLMPoolOn           = "llm_pool_enabled"
	settingLLMPoolBindFallback = "llm_pool_bind_fallback"
	// 任务并发上限:开关 + 上限数。默认关闭;开启后默认上限 5(见 defaultConcurrencyLimit)。
	settingConcurrencyOn    = "task_concurrency_enabled"
	settingConcurrencyLimit = "task_concurrency_limit"
	// 实验功能:noa 模型驱动上下文压缩(norma v0.4.0)。默认关闭——开启后平台接入的四类
	// agent(planner/worker/主 agent/对话)由 noa 接管上下文压缩,取代内置 compaction。
	// 每 run 读一次,切换只影响之后启动的 run。
	settingNoaCompaction = "noa_compaction"
	// 流量保留策略。长期运行时流量库是唯一没有天然上限的数据：默认保留 3 天、
	// 硬上限 3GB，并把 DNS/公共基础设施类主机降级为"只存头不存 body"。
	settingTrafficRetentionDays = "traffic_retention_days"
	settingTrafficMaxBytes      = "traffic_max_bytes"
	settingTrafficHeadOnlyHosts = "traffic_head_only_hosts"
	settingTrafficSkipHosts     = "traffic_skip_hosts"
	// settingPlatformIP 是"平台 IP"（宿主公网入口）的展示值：强制代理下直连不可探测，
	// 顶栏与设置页用它显示平台 IP，而不是一直显示"探测失败"。
	settingPlatformIP = "platform_ip"
	// defaultWebSearchBackend is used when web search is on but no backend was picked.
	defaultWebSearchBackend = "ddgs"
	// deepSeekWebSearchBackend borrows the active LLM profile instead of its own
	// key, so it only works on an anthropic-format profile pointed at DeepSeek.
	deepSeekWebSearchBackend = "deepseek"
	// defaultWorkers is the concurrent work-agent count when the setting is unset.
	// 2 是面向 2C2G 小机器（本项目生产宿主机口径）的默认值：1 个 planner + 2 个
	// worker 已是这档内存的实际上限，再多会在工具子进程/浏览器上 OOM。
	defaultWorkers = 2
	// defaultConcurrencyLimit is the simultaneous-running-task cap when the feature
	// is enabled but no explicit limit was saved.
	defaultConcurrencyLimit = 2
)

// WorkerPool binds a number of worker slots to one LLM profile. Profile IDs are
// encoded as JSON strings to match the frontend LLMProfile API.
type WorkerPool struct {
	ProfileID int64 `json:"profile_id,string"`
	Workers   int   `json:"workers"`
}

func (p *WorkerPool) UnmarshalJSON(data []byte) error {
	var raw struct {
		ProfileID json.RawMessage `json:"profile_id"`
		Workers   int             `json:"workers"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var id int64
	if err := json.Unmarshal(raw.ProfileID, &id); err != nil {
		var text string
		if err := json.Unmarshal(raw.ProfileID, &text); err != nil {
			return fmt.Errorf("profile_id 必须是整数或数字字符串")
		}
		parsed, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
		if err != nil {
			return fmt.Errorf("profile_id 必须是整数或数字字符串")
		}
		id = parsed
	}
	p.ProfileID, p.Workers = id, raw.Workers
	return nil
}

// WorkerSlot is the concrete routing plan for one task run.
type WorkerSlot struct {
	Name      string
	ProfileID int64 // zero means legacy task-router resolution
}

// ValidateWorkerPools validates pool shape without requiring a database. Pool
// entries with duplicate profile IDs are rejected so each profile has one
// unambiguous slot group in the saved order.
func ValidateWorkerPools(pools []WorkerPool) error {
	if len(pools) == 0 {
		return nil
	}
	seen := make(map[int64]bool, len(pools))
	total := 0
	for _, pool := range pools {
		if pool.ProfileID <= 0 {
			return fmt.Errorf("worker_pools 中 profile_id 必须大于 0")
		}
		if pool.Workers <= 0 {
			return fmt.Errorf("worker_pools 中 workers 必须大于 0")
		}
		if seen[pool.ProfileID] {
			return fmt.Errorf("worker_pools 中 profile_id %d 重复", pool.ProfileID)
		}
		seen[pool.ProfileID] = true
		if total > 50-pool.Workers {
			return fmt.Errorf("worker_pools 的 Worker 总数必须在 1 到 50 之间")
		}
		total += pool.Workers
	}
	if total < 1 || total > 50 {
		return fmt.Errorf("worker_pools 的 Worker 总数必须在 1 到 50 之间")
	}
	return nil
}

// ExpandWorkerSlots expands pools in their saved order; invalid or empty legacy
// settings use the historical worker count (default 3).
func ExpandWorkerSlots(pools []WorkerPool, legacy int) ([]WorkerSlot, error) {
	if err := ValidateWorkerPools(pools); err != nil {
		return nil, err
	}
	if len(pools) == 0 {
		if legacy <= 0 {
			legacy = defaultWorkers
		}
		slots := make([]WorkerSlot, legacy)
		for i := range slots {
			slots[i] = WorkerSlot{Name: fmt.Sprintf("work#%d", i+1)}
		}
		return slots, nil
	}
	slots := make([]WorkerSlot, 0)
	for _, pool := range pools {
		for i := 0; i < pool.Workers; i++ {
			slots = append(slots, WorkerSlot{ProfileID: pool.ProfileID})
		}
	}
	for i := range slots {
		slots[i].Name = fmt.Sprintf("work#%d", i+1)
	}
	return slots, nil
}

// ConcurrencyLimit returns whether the simultaneous-running-task cap is enabled and
// its limit (default 2 when enabled but unset). limit is always >=1 when enabled.
//
// The cap is ON unless it was explicitly switched off: a fresh install lands on a
// 2C2G-class box, where two concurrent tasks (2 workers each + PostgreSQL) already
// exhaust memory — OOM-killing the engine mid-run is worse than queueing. Saving
// the setting from the UI stores an explicit true/false, which then takes over.
func (m *Manager) ConcurrencyLimit() (enabled bool, limit int) {
	on, _, _ := m.pg.GetSetting(settingConcurrencyOn)
	if strings.TrimSpace(on) == "false" {
		return false, 0
	}
	limit = defaultConcurrencyLimit
	if v, ok, _ := m.pg.GetSetting(settingConcurrencyLimit); ok {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 1 {
			limit = n
		}
	}
	return true, limit
}

// SetConcurrency persists the running-task concurrency cap. limit<1 is clamped to 1.
func (m *Manager) SetConcurrency(enabled bool, limit int) error {
	if limit < 1 {
		limit = defaultConcurrencyLimit
	}
	if err := m.pg.SetSetting(settingConcurrencyLimit, strconv.Itoa(limit)); err != nil {
		return err
	}
	return m.pg.SetSetting(settingConcurrencyOn, strconv.FormatBool(enabled))
}

// Workers returns the configured concurrent work-agent count (default 3). Read
// per-task at engine.Run, so a change applies to tasks started afterwards.
func (m *Manager) Workers() int {
	v, ok, err := m.pg.GetSetting(settingWorkers)
	if err != nil || !ok {
		return defaultWorkers
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n <= 0 {
		return defaultWorkers
	}
	return n
}

func (m *Manager) WorkerPools() []WorkerPool {
	v, ok, err := m.pg.GetSetting(settingWorkerPools)
	if err != nil || !ok || strings.TrimSpace(v) == "" {
		return []WorkerPool{}
	}
	var pools []WorkerPool
	if json.Unmarshal([]byte(v), &pools) != nil || ValidateWorkerPools(pools) != nil {
		return []WorkerPool{}
	}
	if pools == nil {
		return []WorkerPool{}
	}
	return pools
}

// SetWorkerPools validates profile references at save time and atomically
// synchronizes the legacy workers setting with the pool total. An empty slice
// restores legacy mode; an optional legacy count is used when clearing pools.
func (m *Manager) SetWorkerPools(pools []WorkerPool, legacyWorkers ...int) error {
	if pools == nil {
		pools = []WorkerPool{}
	}
	if err := ValidateWorkerPools(pools); err != nil {
		return err
	}
	if len(pools) > 0 {
		for _, pool := range pools {
			profile, err := m.pg.ProfileByID(pool.ProfileID)
			if err != nil {
				return err
			}
			if profile == nil {
				return fmt.Errorf("worker_pools 中 profile_id %d 不存在", pool.ProfileID)
			}
		}
	}
	b, err := json.Marshal(pools)
	if err != nil {
		return err
	}
	workerCount := m.Workers()
	if len(pools) > 0 {
		workerCount = 0
		for _, pool := range pools {
			workerCount += pool.Workers
		}
	} else if len(legacyWorkers) > 0 {
		if legacyWorkers[0] <= 0 {
			return fmt.Errorf("workers 必须 >0")
		}
		workerCount = legacyWorkers[0]
	}
	return m.pg.SetSettingsAtomic(context.Background(), map[string]string{
		settingWorkerPools: string(b),
		settingWorkers:     strconv.Itoa(workerCount),
	})
}

// SetWorkers persists the concurrent work-agent count. Values <=0 are rejected.
func (m *Manager) SetWorkers(n int) error {
	if n <= 0 {
		return fmt.Errorf("workers 必须 >0")
	}
	return m.pg.SetSetting(settingWorkers, strconv.Itoa(n))
}

// Enrich returns the asset auto-completion engine (may be nil if init failed).
func (m *Manager) Enrich() *enrich.Engine { return m.enrich }

// NewManager connects to PostgreSQL and, if proxyAddr is non-empty, starts the
// traffic-recording proxy. PostgreSQL is required (it is the single data source).
func NewManager(dir, proxyAddr string) (*Manager, error) {
	// Resolve the data dir to an ABSOLUTE path up front. Every data path derives
	// from it — notably the MITM CA cert, whose path is injected into worker shells
	// (SSL_CERT_FILE/CURL_CA_BUNDLE) and read by WebFetch. A relative path (the
	// default is "./data" under `go run`) only resolves when the current working
	// directory happens to match, so curl/WebFetch in a different CWD fail to load
	// the CA → TLS to the proxy breaks (curl 000 / EOF). Absolute makes it CWD-proof.
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	dsn, source, err := pgdb.DSN()
	if err != nil {
		return nil, err
	}
	log.Printf("[pg] 数据库配置来源: %s", source)
	pg, err := pgdb.Open(dsn)
	if err != nil {
		return nil, err
	}
	// A live segment cannot be trusted across a process restart: its end time
	// could be deployment/crash downtime. Clear it before tasks are restored so
	// the next engine admission starts a fresh segment at actual execution time.
	if _, err := pg.ClearOpenTaskRunSegments(); err != nil {
		_ = pg.Close()
		return nil, fmt.Errorf("clear stale task run segments: %w", err)
	}
	if err := pg.RecoverFindingRetests(); err != nil {
		pg.Close()
		return nil, fmt.Errorf("recover finding retests: %w", err)
	}
	if err := pg.EnsureLLMRecordsTable(); err != nil {
		log.Printf("[llmrec] create table: %v", err)
	}
	if err := pg.EnsureLLMUsageTable(); err != nil {
		log.Printf("[llmusage] create table: %v", err)
	}
	m := &Manager{dir: dir, pg: pg, assets: pg.Assets(), tasks: map[string]*Task{}, interceptor: intercept.New(pg)}
	if proxyAddr != "" {
		tr, err := traffic.Open(filepath.Join(dir, "traffic"), proxyAddr)
		if err != nil {
			log.Printf("[traffic] disabled: %v", err)
		} else {
			tr.SetEvidenceHashes(pg.EvidenceTrafficHashes)
			err = tr.RecoverHostDeleteStages(func(_ int64, taskID int64) (bool, error) {
				if taskID <= 0 {
					return false, errors.New("归档流量暂存日志缺少任务 ID")
				}
				task, taskErr := pg.GetTask(taskID)
				if taskErr != nil {
					return false, taskErr
				}
				// Archived/permanently deleted tasks are hidden from GetTask. A
				// restored task is visible and needs the staged traffic put back.
				return task == nil, nil
			})
			if err != nil {
				_ = tr.Close()
				_ = pg.Close()
				return nil, fmt.Errorf("recover traffic delete staging: %w", err)
			}
		}
		if tr != nil {
			m.traffic = tr
			go func() {
				log.Printf("[traffic] recording proxy on %s (set HTTP_PROXY=%s + trust _ca CA)", proxyAddr, tr.ProxyAddr())
				if err := tr.Start(); err != nil {
					log.Printf("[traffic] proxy stopped: %v", err)
				}
			}()
		}
	}
	// Asset auto-completion engine (§5): HTTP probes routed through the recording
	// proxy (via m.ProxyAddr, which honors the traffic-capture toggle).
	m.trafficOn = pg.GetBool(settingTrafficCapture, false)
	// LLM 录制开关（默认关）。录制器每次调用时读取此标志。
	m.llmRecOn = pg.GetBool(settingLLMRecord, false)
	// Load persisted web-search config (default: off). Keys live in JSON lists;
	// migrate the legacy single tavily_search_api_key once into the pool list.
	m.webSearchOn = pg.GetBool(settingWebSearchOn, false)
	m.webSearchTavilyKeys = loadWebSearchKeyList(pg, settingWebSearchTavilyKeys)
	m.webSearchExaKeys = loadWebSearchKeyList(pg, settingWebSearchExaKeys)
	if v, ok, _ := pg.GetSetting(settingTavilyKey); ok && strings.TrimSpace(v) != "" {
		m.webSearchTavilyKeys = mergeWebSearchKeys(m.webSearchTavilyKeys, []string{v}, nil)
		_ = pg.SetSetting(settingWebSearchTavilyKeys, encodeWebSearchKeyList(m.webSearchTavilyKeys))
		_ = pg.SetSetting(settingTavilyKey, "")
	}
	if v, ok, _ := pg.GetSetting(settingWebSearchProxy); ok {
		m.webSearchProxy = v
	}
	m.webSearchPool = agent.NewWebSearchPool(m.webSearchOn, m.webSearchProxy, m.webSearchTavilyKeys, m.webSearchExaKeys)
	// Global egress proxy (default: direct). When capture is on, feed it to the
	// MITM as its upstream so recorded traffic exits through it; when capture is
	// off, ProxyAddr hands it to agents directly (bash env / WebFetch).
	if v, ok, _ := pg.GetSetting(settingGlobalProxy); ok {
		// 启动阶段只装载池内容，不下发策略：egressFw 还没创建，applyEgressPolicy
		// 在这里调用没有意义，稍后 applyEgressPolicy 会一次性覆盖全部候选节点。
		list := parseProxyList(v)
		m.proxies.mu.Lock()
		for _, u := range list {
			m.proxies.nodes = append(m.proxies.nodes, &ProxyNodeView{URL: u})
		}
		if len(list) > 0 {
			m.proxies.active = list[0]
			m.globalProxy = list[0]
		}
		m.proxies.mu.Unlock()
	}
	if v, ok, _ := pg.GetSetting(settingEgressMode); ok {
		m.egressMode = normalizeEgressMode(v)
	} else {
		m.egressMode = "proxy_fallback"
	}
	if m.egressMode == "force_proxy" && m.globalProxy == "" {
		log.Printf("[proxy] 已保存的强制代理模式没有全局代理，回退到代理优先模式")
		m.egressMode = "proxy_fallback"
		if err := pg.SetSetting(settingEgressMode, m.egressMode); err != nil {
			log.Printf("[proxy] 保存回退后的出口策略失败: %v", err)
		}
	}
	// 初始化网络层强制，并按当前配置立刻下发/撤销白名单。必须在任何任务启动前完成。
	m.egressFw = newEgressFirewall()
	// 先把多落地读进内存，再下发白名单：白名单要包含全部启用中的落地，
	// 顺序反了会把落地的地址漏在 REJECT 后面。
	// LoadLandings 同时会把录制代理（MITM）的上游同步成 EffectiveProxy(general)——
	// 只读 global_proxy 会让落地节点形同虚设，捕获到的请求从本机 IP 直连出去。
	if err := m.LoadLandings(); err != nil {
		log.Printf("[landing] 载入落地配置失败: %v", err)
	}
	m.applyEgressPolicy()
	m.enrich = enrich.New(m.assets, m.ProxyAddr, 4)
	// Traffic retention: install the policy on the recorder (if any) and start the
	// periodic pass. Safe when capture is off — the loop no-ops and SetTrafficEnabled
	// installs the policy when it turns on.
	m.trafficStop = make(chan struct{})
	m.ReloadTrafficRetention()
	go m.trafficPruneLoop()
	// Reconcile the seeded browser MCP with the persisted capture state, so a
	// restart with capture already on keeps Playwright routed through the proxy.
	m.syncBrowserMCPProxy()
	return m, nil
}

// TrafficEnabled reports whether traffic capture is on (default off). When off,
// no proxy/traffic tools/prompt are injected into agents (nothing is recorded).
func (m *Manager) TrafficEnabled() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.trafficOn
}

// SetTrafficEnabled persists and applies the traffic-capture toggle. Callers must
// rebuild the agents (applyLLM) afterwards so the new proxy/tools/prompt take hold.
func (m *Manager) SetTrafficEnabled(on bool) error {
	if err := m.pg.SetBool(settingTrafficCapture, on); err != nil {
		return err
	}
	m.mu.Lock()
	m.trafficOn = on
	m.mu.Unlock()
	// A recorder that was off has no policy installed yet; apply it on the way in
	// so the first captured flow already follows the retention rules.
	m.ReloadTrafficRetention()
	// Inject (on) or strip (off) the recording proxy + CA on the browser MCP so
	// Playwright routes through the MITM. Must run after the flag flip above, since
	// ProxyAddr/ProxyCACert honor it. putSettings rebuilds agents next (applyLLM),
	// which re-spawns the MCP with the new args/env.
	m.syncBrowserMCPProxy()
	return nil
}

// LLMRecordEnabled reports whether LLM request/response recording is on
// (默认关；settings.llm_record). The recorder consults this per call, so the
// toggle takes effect immediately without rebuilding agents.
func (m *Manager) LLMRecordEnabled() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.llmRecOn
}

// Defaults for the traffic retention policy. Long-running installs are the reason
// these exist at all: the recording proxy is the only store without a natural
// ceiling, and it shares a disk with PostgreSQL.
const (
	defaultTrafficRetentionDays = 3
	defaultTrafficMaxBytes      = int64(3) << 30 // 3 GiB
	// Resolvers and public infrastructure: their bodies carry no evidence but used
	// to dominate the inline bodies and the trigram index.
	defaultTrafficHeadOnlyHosts = "dns.google, cloudflare-dns.com, dns.alidns.com, api.ipify.org, oast.live"
	// trafficPruneInterval is how often the retention pass runs. Pruning is
	// incremental (batched delete + incremental_vacuum), so it stays cheap.
	trafficPruneInterval = 10 * time.Minute
)

// TrafficRetention reports the policy currently applied to the traffic store.
func (m *Manager) TrafficRetention() traffic.RetentionPolicy {
	if tr := m.Traffic(); tr != nil {
		return tr.Retention()
	}
	return m.loadTrafficRetention()
}

// loadTrafficRetention reads the policy from settings, falling back to defaults.
// An unreadable or malformed value keeps the default instead of disabling the
// cap — a broken setting must not silently let the disk fill.
func (m *Manager) loadTrafficRetention() traffic.RetentionPolicy {
	pol := traffic.RetentionPolicy{
		Days:     defaultTrafficRetentionDays,
		MaxBytes: defaultTrafficMaxBytes,
		HeadOnly: splitHostList(defaultTrafficHeadOnlyHosts),
	}
	if v, ok, err := m.pg.GetSetting(settingTrafficRetentionDays); err == nil && ok {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 {
			pol.Days = n
		}
	}
	if v, ok, err := m.pg.GetSetting(settingTrafficMaxBytes); err == nil && ok {
		if n := parseTrafficBytes(v); n >= 0 {
			pol.MaxBytes = n
		}
	}
	if v, ok, err := m.pg.GetSetting(settingTrafficHeadOnlyHosts); err == nil && ok {
		pol.HeadOnly = splitHostList(v)
	}
	if v, ok, err := m.pg.GetSetting(settingTrafficSkipHosts); err == nil && ok {
		pol.Skip = splitHostList(v)
	}
	return pol
}

// ReloadTrafficRetention re-reads the policy and installs it on the recorder.
// Called at startup, after the traffic-capture toggle changes, and whenever the
// settings page saves.
func (m *Manager) ReloadTrafficRetention() {
	pol := m.loadTrafficRetention()
	if tr := m.Traffic(); tr != nil {
		tr.SetRetention(pol)
	}
}

// splitHostList accepts comma, semicolon, whitespace or newline separated hosts.
func splitHostList(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		switch r {
		case ',', ';', '\n', '\r', '\t', ' ':
			return true
		}
		return false
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// parseTrafficBytes parses "3221225472", "3GB", "512MB". Returns -1 on garbage so
// the caller keeps the default; 0 means "no cap" and is only reachable explicitly.
func parseTrafficBytes(raw string) int64 {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if s == "" {
		return -1
	}
	mult := int64(1)
	for _, suffix := range []struct {
		name string
		mult int64
	}{{"GB", 1 << 30}, {"G", 1 << 30}, {"MB", 1 << 20}, {"M", 1 << 20}, {"KB", 1 << 10}, {"K", 1 << 10}} {
		if strings.HasSuffix(s, suffix.name) {
			s = strings.TrimSpace(strings.TrimSuffix(s, suffix.name))
			mult = suffix.mult
			break
		}
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || n < 0 {
		return -1
	}
	return int64(n * float64(mult))
}

// trafficPruneLoop applies the retention policy periodically until shutdown.
func (m *Manager) trafficPruneLoop() {
	t := time.NewTicker(trafficPruneInterval)
	defer t.Stop()
	for {
		select {
		case <-m.trafficStop:
			return
		case <-t.C:
			m.pruneTrafficOnce()
		}
	}
}

// pruneTrafficOnce runs one retention pass outside the request path.
func (m *Manager) pruneTrafficOnce() {
	tr := m.Traffic()
	if tr == nil || !m.TrafficEnabled() {
		return
	}
	pol := tr.Retention()
	if pol.Days <= 0 && pol.MaxBytes <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	protect := map[string]struct{}{}
	if hosts, err := m.pg.TaskOwnedHosts(); err != nil {
		log.Printf("[traffic] 读取任务主机清单失败，跳过本轮清理: %v", err)
		return
	} else {
		for _, h := range hosts {
			protect[strings.ToLower(h)] = struct{}{}
		}
	}
	keep := map[string]struct{}{}
	if hashes, err := m.pg.EvidenceTrafficHashes(); err != nil {
		// Without this list a prune could collect bodies a bound finding needs, so
		// the pass is skipped rather than run blind.
		log.Printf("[traffic] 读取证据 body 清单失败，跳过本轮清理: %v", err)
		return
	} else {
		for _, h := range hashes {
			keep[h] = struct{}{}
		}
	}
	if st, err := tr.Stats(ctx); err == nil {
		log.Printf("[traffic] 保留清理开始：%d 条 / %.1f MB（索引 %.1f + body %.1f），策略 保留 %d 天 / 上限 %.1f MB / 只存头 %d 个主机",
			st.Exchanges, float64(st.TotalBytes)/1048576, float64(st.IndexBytes)/1048576,
			float64(st.BlobBytes)/1048576, pol.Days, float64(pol.MaxBytes)/1048576, len(pol.HeadOnly))
	}
	start := time.Now()
	res, err := tr.PruneOnce(ctx, keep, protect)
	if err != nil {
		log.Printf("[traffic] 保留清理失败（%.0fs）: %v", time.Since(start).Seconds(), err)
		return
	}
	log.Printf("[traffic] 保留清理完成（%.0fs）：删除 %d 条（按龄 %d / 按量 %d），索引回收 %.1f MB，body 回收 %.1f MB",
		time.Since(start).Seconds(), res.Deleted, res.ByAge, res.BySize,
		float64(res.Reclaimed)/1048576, float64(res.BlobsBytes)/1048576)
}

// SetLLMRecordEnabled persists and applies the LLM-record toggle. Effective at
// once — no applyLLM needed, since the recorder reads the flag on every call.
func (m *Manager) SetLLMRecordEnabled(on bool) error {
	if err := m.pg.SetBool(settingLLMRecord, on); err != nil {
		return err
	}
	m.mu.Lock()
	m.llmRecOn = on
	m.mu.Unlock()
	return nil
}

// NoaCompactionEnabled reports whether the experimental noa context-compression
// mechanism is on (默认关；settings.noa_compaction). Read per agent run via the
// injected resolver, so a toggle takes effect on the next run without rebuild.
func (m *Manager) NoaCompactionEnabled() bool {
	return m.pg.GetBool(settingNoaCompaction, false)
}

// SetNoaCompaction persists the noa toggle. Effective on the next agent run —
// the resolver reads it per run, so no rebuild is needed.
func (m *Manager) SetNoaCompaction(on bool) error {
	return m.pg.SetBool(settingNoaCompaction, on)
}

// LLMPoolEnabled reports whether LLM failover ("轮询") is on（默认关；
// settings.llm_pool_enabled）。
//
// 为什么默认关：轮询会在多个配置之间自动切换，一旦某个配置额度耗尽或报错，
// 请求会悄悄落到另一个模型上——同一任务里可能前几轮用 A、后几轮用 B，输出口径
// 不一致且难以复盘。新部署的人往往只配了一个配置，此时轮询没有任何收益；等到
// 真的配了多条、也确实希望自动兜底时，再显式打开更符合预期。
// Read when the provider chain is built (applyLLM), so a change requires a
// rebuild — putSettings does that.
func (m *Manager) LLMPoolEnabled() bool {
	if m.pg == nil {
		return false
	}
	return m.pg.GetBool(settingLLMPoolOn, false)
}

// SetLLMPoolEnabled persists the failover toggle. Callers rebuild agents
// (applyLLM) afterwards so it takes effect.
func (m *Manager) SetLLMPoolEnabled(on bool) error { return m.pg.SetBool(settingLLMPoolOn, on) }

// LLMPoolBindFallback reports whether an agent/task that is BOUND to a specific
// profile still falls back to the chain when that profile fails (默认关：绑定即
// 独占，失败即失败). Only meaningful while LLMPoolEnabled.
func (m *Manager) LLMPoolBindFallback() bool {
	if m.pg == nil {
		return false
	}
	return m.pg.GetBool(settingLLMPoolBindFallback, false)
}

// SetLLMPoolBindFallback persists the bound-profile fallback toggle. Callers
// rebuild agents (applyLLM) afterwards.
func (m *Manager) SetLLMPoolBindFallback(on bool) error {
	return m.pg.SetBool(settingLLMPoolBindFallback, on)
}

// WebSearchSettings returns the current web-search config: master switch,
// dedicated search proxy (empty = follow global), and the two key pools.
func (m *Manager) WebSearchSettings() (on bool, proxy string, tavilyKeys, exaKeys []string) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.webSearchOn, m.webSearchProxy, append([]string(nil), m.webSearchTavilyKeys...), append([]string(nil), m.webSearchExaKeys...)
}

func loadWebSearchKeyList(pg *pgdb.DB, setting string) []string {
	raw, ok, _ := pg.GetSetting(setting)
	if !ok || strings.TrimSpace(raw) == "" {
		return nil
	}
	var keys []string
	if err := json.Unmarshal([]byte(raw), &keys); err != nil {
		keys = strings.FieldsFunc(raw, func(r rune) bool { return r == '\n' || r == ',' || r == ';' })
	}
	return dedupeWebSearchKeys(keys)
}

func dedupeWebSearchKeys(keys []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(keys))
	for _, raw := range keys {
		k := strings.TrimSpace(raw)
		if k == "" || seen[agent.WebSearchKeyID(k)] {
			continue
		}
		seen[agent.WebSearchKeyID(k)] = true
		out = append(out, k)
	}
	return out
}

func encodeWebSearchKeyList(keys []string) string {
	b, _ := json.Marshal(dedupeWebSearchKeys(keys))
	return string(b)
}

// mergeWebSearchKeys adds new keys and removes keys identified by their stable
// id (agent.WebSearchKeyID) or exact value. Existing order is preserved; new
// keys append in the supplied order.
func mergeWebSearchKeys(current, add, remove []string) []string {
	removeIDs := map[string]bool{}
	for _, r := range remove {
		r = strings.TrimSpace(r)
		if r != "" {
			removeIDs[r] = true
			removeIDs[agent.WebSearchKeyID(r)] = true
		}
	}
	out := make([]string, 0, len(current)+len(add))
	seen := map[string]bool{}
	for _, raw := range current {
		k := strings.TrimSpace(raw)
		if k == "" {
			continue
		}
		id := agent.WebSearchKeyID(k)
		if removeIDs[id] || removeIDs[k] || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, k)
	}
	for _, raw := range add {
		k := strings.TrimSpace(raw)
		if k == "" {
			continue
		}
		id := agent.WebSearchKeyID(k)
		if removeIDs[id] || removeIDs[k] || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, k)
	}
	return out
}

func (m *Manager) resolvedWebSearchProxy(proxy string) string {
	proxy = strings.TrimSpace(proxy)
	if proxy == "" && m.ForceProxyOnly() {
		proxy = strings.TrimSpace(m.EffectiveProxy(pgdb.PurposeSearch))
	}
	return proxy
}

// WebSearchStatus returns the live (secret-free) key-pool snapshot for the UI.
func (m *Manager) WebSearchStatus() agent.WebSearchStatus {
	if m == nil || m.webSearchPool == nil {
		return agent.WebSearchStatus{Enabled: false, Tavily: []agent.WebSearchKeyInfo{}, Exa: []agent.WebSearchKeyInfo{}, DDGS: agent.WebSearchDDGSStatus{Status: "idle"}}
	}
	return m.webSearchPool.Status()
}

// WebSearchFallbackProxy 返回 force_proxy 下"跟随全局代理"时实际使用的搜索出口：
// EffectiveProxy(search) 已按 search 用途落地 → general 落地 → 全局代理 的顺序回落。
func (m *Manager) WebSearchFallbackProxy() string {
	if m == nil || !m.ForceProxyOnly() {
		return ""
	}
	return strings.TrimSpace(m.EffectiveProxy(pgdb.PurposeSearch))
}

// WebSearchOpts returns the config as the agent-package struct pushed into each
// agent. The Pool pointer is shared across all agents so key state/cooldowns/cache
// are global; resolvedProxy follows the same search-purpose landing fallback as
// before (explicit web_search_proxy → PurposeSearch landing → general → global).
func (m *Manager) WebSearchOpts() agent.WebSearchOpts {
	on, proxy, tavilyKeys, exaKeys := m.WebSearchSettings()
	proxy = m.resolvedWebSearchProxy(proxy)
	m.mu.RLock()
	pool := m.webSearchPool
	m.mu.RUnlock()
	if pool != nil {
		pool.Configure(on, proxy, tavilyKeys, exaKeys)
	}
	return agent.WebSearchOpts{Enabled: on, Backend: "multi", Proxy: proxy, Pool: pool}
}

// SetWebSearch persists the master switch, optional proxy and key additions /
// removals. Keys are identified for removal by agent.WebSearchKeyID or by exact
// value. legacyTavilyKey is the old single-key field; when non-empty it is added
// to the Tavily pool. Passing nil leaves the corresponding field unchanged.
func (m *Manager) SetWebSearch(on bool, addTavily, removeTavily, addExa, removeExa []string, proxy *string, legacyTavilyKey *string) error {
	if proxy != nil {
		// 搜索出口只允许"跟随全局代理"（空）或全局代理池里的节点：手填一个不在池里的
		// 地址既不会被白名单放行，节点挂了也没人替你切。
		if p := strings.TrimSpace(*proxy); p != "" {
			known := false
			for _, g := range m.GlobalProxies() {
				if g == p {
					known = true
					break
				}
			}
			if !known {
				return fmt.Errorf("web_search_proxy 只能为空（跟随全局代理）或从全局代理节点中选择")
			}
		}
	}
	m.mu.RLock()
	tavilyKeys := append([]string(nil), m.webSearchTavilyKeys...)
	exaKeys := append([]string(nil), m.webSearchExaKeys...)
	currentProxy := m.webSearchProxy
	m.mu.RUnlock()
	if legacyTavilyKey != nil && strings.TrimSpace(*legacyTavilyKey) != "" {
		addTavily = append(addTavily, *legacyTavilyKey)
	}
	tavilyKeys = mergeWebSearchKeys(tavilyKeys, addTavily, removeTavily)
	exaKeys = mergeWebSearchKeys(exaKeys, addExa, removeExa)
	if proxy != nil {
		currentProxy = strings.TrimSpace(*proxy)
	}
	if err := m.pg.SetBool(settingWebSearchOn, on); err != nil {
		return err
	}
	if err := m.pg.SetSetting(settingWebSearchTavilyKeys, encodeWebSearchKeyList(tavilyKeys)); err != nil {
		return err
	}
	if err := m.pg.SetSetting(settingWebSearchExaKeys, encodeWebSearchKeyList(exaKeys)); err != nil {
		return err
	}
	if proxy != nil {
		if err := m.pg.SetSetting(settingWebSearchProxy, currentProxy); err != nil {
			return err
		}
	}
	_ = m.pg.SetSetting(settingWebSearchBackend, "multi")
	m.mu.Lock()
	m.webSearchOn = on
	m.webSearchTavilyKeys = tavilyKeys
	m.webSearchExaKeys = exaKeys
	m.webSearchProxy = currentProxy
	pool := m.webSearchPool
	m.mu.Unlock()
	if pool != nil {
		pool.Configure(on, m.resolvedWebSearchProxy(currentProxy), tavilyKeys, exaKeys)
	}
	m.applyEgressPolicy() // 搜索代理变了，白名单要跟上
	return nil
}

// TestWebSearch runs one real search against the current pool with an optional
// proxy override (the settings form's unsaved value). It restores the pool's
// configured proxy afterwards.
func (m *Manager) TestWebSearch(ctx context.Context, proxyOverride, query string, limit int) (string, []actool.SearchResult, error) {
	on, proxy, tavilyKeys, exaKeys := m.WebSearchSettings()
	if strings.TrimSpace(proxyOverride) != "" {
		proxy = proxyOverride
	}
	proxy = m.resolvedWebSearchProxy(proxy)
	m.mu.RLock()
	pool := m.webSearchPool
	m.mu.RUnlock()
	if pool == nil {
		return "", nil, fmt.Errorf("web search pool unavailable")
	}
	pool.Configure(on, proxy, tavilyKeys, exaKeys)
	provider, results, err := pool.Search(ctx, query, limit)
	// restore the resolved saved proxy after the override test
	_, savedProxy, tk, ek := m.WebSearchSettings()
	pool.Configure(on, m.resolvedWebSearchProxy(savedProxy), tk, ek)
	return provider, results, err
}

// browserMCPName is the seeded Playwright MCP whose proxy args + CA env are kept
// in sync with the traffic-capture toggle.
const browserMCPName = "browser"

// syncBrowserMCPProxy reconciles the seeded browser MCP's proxy args + CA env with
// the current egress state: capture on → route through the recording MITM and
// trust its CA, capture off → use the configured global proxy directly, and direct
// mode → strip the proxy. Idempotent, and a no-op if the user deleted/renamed the
// MCP. Must be called WITHOUT m.mu held (ProxyAddr/ProxyCACert take the lock).
func (m *Manager) syncBrowserMCPProxy() {
	servers, err := m.pg.ListMCP()
	if err != nil {
		log.Printf("[mcp] browser 代理同步: 读取 MCP 列表失败: %v", err)
		return
	}
	var srv *pgdb.MCPServer
	for _, s := range servers {
		if s.Name == browserMCPName {
			srv = s
			break
		}
	}
	if srv == nil {
		return // user removed/renamed it — leave it alone
	}

	proxy := m.ProxyAddr()  // "" when capture off
	cert := m.ProxyCACert() // "" when capture off

	args := stripProxyArgs(decodeStrSlice(srv.Args))
	env := decodeStrMap(srv.Env)
	delete(env, "NODE_EXTRA_CA_CERTS")
	if proxy != "" {
		args = append(args, "--proxy-server", proxy)
		if cert != "" {
			env["NODE_EXTRA_CA_CERTS"] = cert
		}
	}
	srv.Args = encodeJSON(args)
	srv.Env = encodeJSON(env)
	if _, err := m.pg.SaveMCP(srv); err != nil {
		log.Printf("[mcp] browser 代理同步失败: %v", err)
		return
	}
	if proxy != "" {
		log.Printf("[mcp] browser MCP 已挂捕获代理 %s (CA %s)", proxy, cert)
	} else {
		log.Printf("[mcp] browser MCP 已移除捕获代理配置")
	}
}

// stripProxyArgs removes any --proxy-server/--proxy-bypass flags (both "--flag val"
// and "--flag=val" forms) so they can be re-added cleanly from current state,
// without mutating the input slice.
func stripProxyArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--proxy-server" || a == "--proxy-bypass" {
			i++ // skip the following value too
			continue
		}
		if strings.HasPrefix(a, "--proxy-server=") || strings.HasPrefix(a, "--proxy-bypass=") {
			continue
		}
		out = append(out, a)
	}
	return out
}

func decodeStrSlice(raw json.RawMessage) []string {
	var out []string
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}

func decodeStrMap(raw json.RawMessage) map[string]string {
	out := map[string]string{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}

func encodeJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

// HostTools are runtime host-provided tools added to EVERY agent's base list (via
// ToolAugment); the tools table then filters them per-agent binding. Currently the
// traffic tools, gated by the global capture switch: empty when capture is off, so
// no agent gets traffic_search/traffic_get regardless of binding.
func (m *Manager) HostTools() []actool.CoreTool {
	if m.traffic == nil || !m.TrafficEnabled() {
		return nil
	}
	return m.traffic.Tools()
}

func (m *Manager) Assets() *pgdb.AssetStore  { return m.assets }
func (m *Manager) PG() *pgdb.DB              { return m.pg }
func (m *Manager) Traffic() *traffic.Traffic { return m.traffic }

// ProxyAddr returns the egress proxy address agents route target traffic through:
//   - capture ON  → the recording MITM proxy (which itself exits via the global
//     proxy when one is set); agents also get its CA (see ProxyCACert).
//   - capture OFF → the global egress proxy directly (empty CA — real target
//     certs), or "" when the selected mode forces direct access.
//
// In proxy modes the global proxy takes effect at the MITM's upstream when
// capturing, and in the agent's own bash env / WebFetch when capture is off.
//
// 多落地：这条路径代表"目标流量"的总入口，因此按 general 用途选路；扫描等
// 需要独立出口的流量由调用方改用 EffectiveProxy(PurposeScan)。
func (m *Manager) ProxyAddr() string {
	if m.traffic != nil && m.TrafficEnabled() {
		return m.traffic.ProxyAddr()
	}
	if m.EgressMode() == "direct" {
		return ""
	}
	return m.EffectiveProxy(pgdb.PurposeGeneral)
}

// ProxyCACert returns the CA cert path agents must trust to verify HTTPS through
// the egress proxy. Non-empty ONLY when traffic capture is on (the MITM re-signs
// certs): the global proxy used directly (capture off) is a plain forwarder that
// preserves real target certs, so no custom CA is needed there. Its emptiness is
// also the worker's "recording off" signal (see workerSystem).
func (m *Manager) ProxyCACert() string {
	if m.traffic == nil || !m.TrafficEnabled() {
		return ""
	}
	return m.traffic.CACertPath()
}

// GlobalProxy returns the configured global egress proxy URL (empty = direct).
func (m *Manager) GlobalProxy() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.globalProxy
}

func normalizeEgressMode(v string) string {
	switch strings.TrimSpace(strings.ToLower(v)) {
	case "force_proxy", "proxy_fallback", "direct":
		return strings.TrimSpace(strings.ToLower(v))
	default:
		return "proxy_fallback"
	}
}

// platformIP 返回"平台 IP"的展示值：设置里登记的值，没登记就空（此时顶栏按直连探测结果走）。
func (m *Manager) platformIP() string {
	if m == nil || m.pg == nil {
		return ""
	}
	if v, ok, err := m.pg.GetSetting(settingPlatformIP); err == nil && ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func (m *Manager) EgressMode() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return normalizeEgressMode(m.egressMode)
}

// ForceProxyOnly reports whether the current egress policy requires every
// outbound connection to leave through the global proxy. The guard uses it to
// refuse raw-socket tools (nmap/masscan/hydra/nc/dig/...) that ignore the
// injected *_PROXY variables and would therefore leak the host's real IP.
func (m *Manager) ForceProxyOnly() bool {
	if m == nil {
		return false
	}
	return m.EgressMode() == "force_proxy"
}

// SetEgress applies egress_mode and/or global_proxy as ONE decision.
//
// 为什么不能分开校验：两个字段互相约束——force_proxy 不允许空代理，而清空代理
// 只在非强制模式下合法。分两次调用时，无论先应用哪个，"开启强制代理+填代理" 或
// "退出强制代理+清空代理"这两种在新手引导里最常见的组合都会 400。
// 这里先把两者合成为目标状态，校验通过后再一起落库并一次性下发防火墙。
func (m *Manager) SetEgress(mode, proxy *string) error {
	m.mu.RLock()
	curMode := normalizeEgressMode(m.egressMode)
	curProxy := m.globalProxy
	m.mu.RUnlock()

	newMode := curMode
	if mode != nil {
		newMode = strings.TrimSpace(strings.ToLower(*mode))
		switch newMode {
		case "force_proxy", "proxy_fallback", "direct":
		default:
			return fmt.Errorf("egress_mode 必须是 force_proxy、proxy_fallback 或 direct")
		}
	}
	newProxy := curProxy
	if proxy != nil {
		newProxy = strings.TrimSpace(*proxy)
	}
	// 全局代理支持多节点：一行一个，顺序即优先级（见 proxy_pool.go）。
	list := parseProxyList(newProxy)
	if newProxy != "" && len(list) == 0 {
		return fmt.Errorf("代理地址无效：需要 http/https/socks5://host:port，可一行一个")
	}
	if newMode == "force_proxy" && len(list) == 0 {
		return fmt.Errorf("强制代理模式必须至少配置一条全局代理（填好代理地址，或改用 proxy_fallback）")
	}

	if proxy != nil {
		if err := m.pg.SetSetting(settingGlobalProxy, newProxy); err != nil {
			return err
		}
	}
	if mode != nil {
		if err := m.pg.SetSetting(settingEgressMode, newMode); err != nil {
			return err
		}
	}
	m.mu.Lock()
	m.egressMode = newMode
	m.mu.Unlock()
	m.SetGlobalProxies(list)

	if m.traffic != nil {
		// Same rule as startup: the MITM upstream is whatever agents would use,
		// so a landing-only configuration still exits through the landing.
		m.syncTrafficUpstream()
	}
	m.syncBrowserMCPProxy()
	m.applyEgressPolicy()
	return nil
}

// SetEgressMode changes only the mode (kept for callers that touch one field).
func (m *Manager) SetEgressMode(mode string) error {
	return m.SetEgress(&mode, nil)
}

// SetGlobalProxy validates, persists and applies the global egress proxy
// (http/https/socks5, optional user:pass; empty = direct). It updates the MITM's
// upstream immediately; callers must rebuild agents (applyLLM) afterwards so the
// capture-off path (bash env / WebFetch) picks up the change too.
func (m *Manager) SetGlobalProxy(raw string) error {
	raw = strings.TrimSpace(raw)
	if m.EgressMode() == "force_proxy" && raw == "" {
		return fmt.Errorf("强制代理模式不能清空全局代理")
	}
	list := parseProxyList(raw)
	if raw != "" && len(list) == 0 {
		return fmt.Errorf("代理地址无效：需要 http/https/socks5://host:port，可一行一个")
	}
	if err := m.pg.SetSetting(settingGlobalProxy, raw); err != nil {
		return err
	}
	m.SetGlobalProxies(list)
	if m.traffic != nil {
		// And again: prefer the landing over the raw global value.
		m.syncTrafficUpstream()
	}
	// Keep the browser MCP's egress in sync with the new global proxy too.
	m.syncBrowserMCPProxy()
	// 落地代理变了，出站白名单的目的地必须跟着换，否则新代理连不上、旧代理仍开着口子。
	m.applyEgressPolicy()
	return nil
}

func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Stop the retention loop before the recorder closes its database.
	if m.trafficStop != nil {
		m.trafficStopOnce.Do(func() { close(m.trafficStop) })
	}
	if m.traffic != nil {
		m.traffic.Close()
	}
	return m.pg.Close()
}

// isTerminalStatus reports whether a task status is terminal (done/failed/timeout).
// Package-local shim over db.IsTerminal so all server files share one definition.
func isTerminalStatus(status string) bool { return pgdb.IsTerminal(status) }

// unixOrZero returns t's unix seconds, or 0 when the time is nil.
func unixOrZero(t *time.Time) int64 {
	if t == nil {
		return 0
	}
	return t.Unix()
}

func unixNanoOrZero(t *time.Time) int64 {
	if t == nil {
		return 0
	}
	return t.UnixNano()
}

func taskFromPG(pt *pgdb.Task, store *pgdb.ExplorationStore, ic *intercept.Interceptor, forceProxy func() bool) *Task {
	return &Task{
		ID: strconv.FormatInt(pt.ID, 10), ExpID: pt.ExplorationID,
		Name:       pt.Name,
		Remark:     pt.Remark,
		CategoryID: cloneInt64Ptr(pt.CategoryID), CategoryName: pt.CategoryName,
		PinnedAt:    unixOrZero(pt.PinnedAt),
		Description: pt.Description, Goal: pt.Goal, CreatedAt: pt.CreatedAt.Unix(), Paused: pt.Paused, Queued: pt.Queued,
		QueuedAt: unixNanoOrZero(pt.QueuedAt), QueueMode: pt.QueueMode,
		CompletedAt: unixOrZero(pt.CompletedAt), Status: pt.Status, ParentRef: pt.ParentRef,
		LLMProfileID:  pt.LLMProfileID,
		LLMProfileIDs: append([]int64(nil), pt.LLMProfileIDs...), ActiveLLMProfileID: pt.ActiveLLMProfileID,
		LLMChainRevision: pt.LLMChainRevision,
		LLMFailoverState: pt.LLMFailoverState, LLMFailoverReason: pt.LLMFailoverReason,
		SourceTaskIDs:  append([]int64(nil), pt.SourceTaskIDs...),
		CompanyIDs:     append([]int64(nil), pt.CompanyIDs...),
		TimeoutSeconds: pt.TimeoutSeconds, PlanHeartbeatSeconds: pt.PlanHeartbeatSeconds,
		CoverageEnabled: pt.CoverageEnabled, WorkerCount: pt.WorkerCount,
		FirstRunAt: unixOrZero(pt.FirstRunAt), DeadlineAt: unixOrZero(pt.DeadlineAt),
		ActiveRunSeconds: pt.ActiveRunSeconds, RunSegmentStartedAt: unixOrZero(pt.RunSegmentStartedAt),
		Store: store, Guard: newTaskGuard(ic, forceProxy), notify: make(chan struct{}, 1),
	}
}

// UpdateTaskMetadata changes list-only task metadata without interrupting any
// planner, main-agent, or worker call.
func (m *Manager) UpdateTaskMetadata(taskID string, patch pgdb.TaskPatch) (*Task, error) {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	id, err := strconv.ParseInt(taskID, 10, 64)
	if err != nil || id <= 0 {
		return nil, nil
	}
	updated, err := m.pg.UpdateTask(id, patch)
	if err != nil || updated == nil {
		return nil, err
	}
	m.mu.RLock()
	task := m.tasks[taskID]
	m.mu.RUnlock()
	if task == nil {
		return nil, nil
	}
	task.updateLifecycle(func(state *taskLifecycleState) {
		state.Name = updated.Name
		state.Remark = updated.Remark
		state.PinnedAt = unixOrZero(updated.PinnedAt)
	})
	return task, nil
}

// CreateTask creates a task + its exploration and makes it active.
// timeoutSeconds is the task-level wall-clock budget (0 = 不限时).
func (m *Manager) CreateTask(description, goal string, llmProfileID *int64, timeoutSeconds, planHeartbeatSeconds int) (*Task, error) {
	var ids []int64
	if llmProfileID != nil {
		ids = []int64{*llmProfileID}
	}
	return m.CreateTaskWithOptions(description, goal, pgdb.TaskCreateOptions{
		LLMProfileIDs: ids, TimeoutSeconds: timeoutSeconds, PlanHeartbeatSeconds: planHeartbeatSeconds,
	})
}

func (m *Manager) CreateTaskWithOptions(description, goal string, opts pgdb.TaskCreateOptions) (*Task, error) {
	if len(opts.CompanyIDs) > 0 {
		m.companyMu.Lock()
		defer m.companyMu.Unlock()
	}
	pt, err := m.pg.CreateTaskWithOptions(description, goal, opts)
	if err != nil {
		return nil, err
	}
	t := taskFromPG(pt, m.pg.Exploration(pt.ExplorationID), m.interceptor, m.ForceProxyOnly)
	m.mu.Lock()
	m.tasks[t.ID] = t
	m.active = t.ID
	m.mu.Unlock()
	return t, nil
}

// RenameTaskCategory persists a category name and refreshes every live task DTO
// that references it. taskStateMu keeps this ordered with task reassignment.
func (m *Manager) RenameTaskCategory(id int64, name string) (*pgdb.TaskCategory, error) {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	category, err := m.pg.RenameTaskCategory(id, name)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, task := range m.tasks {
		task.updateLifecycle(func(state *taskLifecycleState) {
			if state.CategoryID != nil && *state.CategoryID == id {
				state.CategoryName = category.Name
			}
		})
	}
	return category, nil
}

// DeleteTaskCategory moves all affected live tasks to the uncategorized bucket.
func (m *Manager) DeleteTaskCategory(id int64) (bool, error) {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	deleted, err := m.pg.DeleteTaskCategory(id)
	if err != nil || !deleted {
		return deleted, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, task := range m.tasks {
		task.updateLifecycle(func(state *taskLifecycleState) {
			if state.CategoryID != nil && *state.CategoryID == id {
				state.CategoryID = nil
				state.CategoryName = ""
			}
		})
	}
	return true, nil
}

// SetTaskCategory updates one live task without interrupting its runtime.
func (m *Manager) SetTaskCategory(taskID string, categoryID *int64) (*pgdb.TaskCategory, error) {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	id, err := strconv.ParseInt(taskID, 10, 64)
	if err != nil || id <= 0 {
		return nil, pgdb.ErrTaskCategoryTaskNotFound
	}
	category, err := m.pg.SetTaskCategory(id, categoryID)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	task := m.tasks[taskID]
	m.mu.RUnlock()
	if task != nil {
		task.updateLifecycle(func(state *taskLifecycleState) {
			state.CategoryID = cloneInt64Ptr(categoryID)
			state.CategoryName = ""
			if category != nil {
				state.CategoryName = category.Name
			}
		})
	}
	return category, nil
}

// SetTasksCategory applies one category change to several tasks at once. The
// database write and the in-memory refresh share taskStateMu, so a concurrent
// single-task update cannot interleave and leave a live DTO stale. The returned
// set holds the ids that were actually moved; callers report the rest as gone.
func (m *Manager) SetTasksCategory(taskIDs []string, categoryID *int64) (map[string]bool, *pgdb.TaskCategory, error) {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	numeric := make([]int64, 0, len(taskIDs))
	for _, taskID := range taskIDs {
		id, err := strconv.ParseInt(taskID, 10, 64)
		if err != nil || id <= 0 {
			return nil, nil, pgdb.ErrTaskCategoryTaskNotFound
		}
		numeric = append(numeric, id)
	}
	updatedIDs, category, err := m.pg.SetTasksCategory(numeric, categoryID)
	if err != nil {
		return nil, nil, err
	}
	categoryName := ""
	if category != nil {
		categoryName = category.Name
	}
	updated := make(map[string]bool, len(updatedIDs))
	m.mu.RLock()
	tasks := make([]*Task, 0, len(updatedIDs))
	for _, id := range updatedIDs {
		taskID := strconv.FormatInt(id, 10)
		updated[taskID] = true
		if task := m.tasks[taskID]; task != nil {
			tasks = append(tasks, task)
		}
	}
	m.mu.RUnlock()
	for _, task := range tasks {
		task.updateLifecycle(func(state *taskLifecycleState) {
			state.CategoryID = cloneInt64Ptr(categoryID)
			state.CategoryName = categoryName
		})
	}
	return updated, category, nil
}

// DeleteCompanyWithAssets keeps the database cascade and live task handles in
// one manager-level critical section. This closes the gap where a task could
// commit its company scope immediately before registration and miss the
// post-delete in-memory sweep.
func (m *Manager) DeleteCompanyWithAssets(id int64, deleteAssets bool) (int64, error) {
	m.companyMu.Lock()
	defer m.companyMu.Unlock()
	assetsDeleted, err := m.pg.Companies().DeleteCompanyWithAssets(id, deleteAssets)
	if err != nil {
		return 0, err
	}
	m.mu.Lock()
	for _, task := range m.tasks {
		task.updateLifecycle(func(state *taskLifecycleState) {
			companyIDs := make([]int64, 0, len(state.CompanyIDs))
			for _, companyID := range state.CompanyIDs {
				if companyID != id {
					companyIDs = append(companyIDs, companyID)
				}
			}
			state.CompanyIDs = companyIDs
		})
	}
	m.mu.Unlock()
	return assetsDeleted, nil
}

// ReplaceTaskLLMProfiles resets a task's ordered provider chain and mirrors the
// committed state onto the live task handle. Terminal tasks are editable too —
// their 主 Agent 对话 keeps running on the chain after the task finishes.
func (m *Manager) ReplaceTaskLLMProfiles(id string, profileIDs []int64, activeProfileID int64) (int64, error) {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return 0, err
	}
	if err := m.pg.ReplaceTaskLLMProfiles(n, profileIDs, activeProfileID); err != nil {
		return 0, err
	}
	pt, err := m.pg.GetTask(n)
	if err != nil || pt == nil {
		return 0, err
	}
	m.mu.Lock()
	if task := m.tasks[id]; task != nil {
		task.setLLMState(pt.LLMProfileID, pt.ActiveLLMProfileID, pt.LLMProfileIDs, pt.LLMChainRevision, pt.LLMFailoverState, pt.LLMFailoverReason)
	}
	m.mu.Unlock()
	// 终态任务不重开额度阻塞意图:任务已经没有 worker 在跑,重开只会把它们从
	// blocked 挪到 open——那里既没人执行,也不再满足「重跑意图」的可重跑条件,
	// 反而变成死状态。终态任务想接着跑,走重跑意图/新增目标,那条路会把任务重新
	// admit 回运行态。
	if pgdb.IsTerminal(pt.Status) {
		return 0, nil
	}
	if task, ok := m.Task(id); ok {
		reopened, reopenErr := task.Store.ReopenIntentsByBlockedReason(pgdb.IntentBlockedLLMQuota)
		if reopenErr != nil {
			return reopened, reopenErr
		}
		return reopened, nil
	}
	return 0, nil
}

// LoadExisting rebuilds in-memory task handles from the PG task registry.
func (m *Manager) LoadExisting() []*Task {
	pts, err := m.pg.ListTasks()
	if err != nil {
		log.Printf("[manager] reload: %v", err)
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var loaded []*Task
	for _, pt := range pts {
		id := strconv.FormatInt(pt.ID, 10)
		if _, ok := m.tasks[id]; ok {
			continue
		}
		t := taskFromPG(pt, m.pg.Exploration(pt.ExplorationID), m.interceptor, m.ForceProxyOnly)
		m.tasks[id] = t
		loaded = append(loaded, t)
	}
	if m.active == "" {
		var newest *Task
		for _, t := range m.tasks {
			if newest == nil || t.CreatedAt > newest.CreatedAt {
				newest = t
			}
		}
		if newest != nil {
			m.active = newest.ID
		}
	}
	if len(loaded) > 0 {
		log.Printf("[manager] reloaded %d task(s) from PG", len(loaded))
	}
	return loaded
}

// SetTaskPaused persists a task's paused state.
func (m *Manager) SetTaskPaused(id string, paused bool) error {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return err
	}
	active, started, err := m.pg.SetPausedRuntime(n, paused)
	if err != nil {
		return err
	}
	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			state.Paused = paused
			state.ActiveRunSeconds = active
			state.RunSegmentStartedAt = unixOrZero(started)
		})
	}
	m.mu.Unlock()
	return nil
}

// ApplyTaskAdmission atomically commits the lifecycle fields controlled by the
// concurrency scheduler. Keeping status, paused and queue metadata in one UPDATE
// prevents a failed resume from leaving a task half-revived (for example running
// but still user-paused, or dequeued without an Engine start).
//
// preservePosition applies only when the row is already queued. A repeated
// admission keeps its FIFO timestamp; a task that was explicitly paused and is
// now re-queued receives a fresh tail position.
func (m *Manager) ApplyTaskAdmission(id, expectedStatus, status string, queued bool, mode string, preservePosition bool) error {
	return m.applyTaskAdmission(id, expectedStatus, status, queued, mode, preservePosition, nil)
}

// Manual task control records its schedule override in the admission commit, so
// failed resumes cannot bypass a calendar and FIFO promotion preserves it.
func (m *Manager) applyTaskAdmission(id, expectedStatus, status string, queued bool, mode string, preservePosition bool, manualUntil *time.Time) error {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return err
	}
	if queued {
		if mode != "bootstrap" && mode != "resume" {
			return fmt.Errorf("invalid queue mode %q", mode)
		}
	} else {
		mode = ""
	}

	var queuedAt, completedAt, firstRunAt, deadlineAt, segmentStartedAt sql.NullTime
	var activeRunSeconds int64
	var committedMode string
	err = m.pg.QueryRow(`UPDATE tasks
	SET status=$2,
	    completed_at=CASE
	        WHEN $2 IN ('done','failed','timeout') THEN COALESCE(completed_at, now())
	        ELSE NULL
	    END,
	    paused=false, schedule_paused=false,
	    schedule_manual_until=COALESCE($7::timestamptz, schedule_manual_until),
	    queued=$3,
	    queued_at=CASE
	        WHEN NOT $3 THEN NULL
	        WHEN $5 AND queued THEN COALESCE(queued_at, now())
	        ELSE now()
	    END,
	    queue_mode=CASE
	        WHEN NOT $3 THEN ''
	        WHEN ($5 AND queued AND queue_mode='bootstrap') OR $4='bootstrap' THEN 'bootstrap'
	        ELSE 'resume'
	    END,
	    first_run_at=CASE
	        WHEN $6='timeout' AND $2 NOT IN ('done','failed','timeout') THEN NULL
	        ELSE first_run_at
	    END,
	    deadline_at=CASE
	        WHEN $6='timeout' AND $2 NOT IN ('done','failed','timeout') THEN NULL
	        ELSE deadline_at
	    END
	    ,active_run_seconds=active_run_seconds + CASE WHEN ($3 OR $2 IN ('done','failed','timeout')) AND run_segment_started_at IS NOT NULL THEN GREATEST(0, FLOOR(EXTRACT(EPOCH FROM (now() - run_segment_started_at)))::bigint) ELSE 0 END
	    ,run_segment_started_at=CASE WHEN $3 OR $2 IN ('done','failed','timeout') THEN NULL ELSE run_segment_started_at END
	WHERE id=$1 AND deleted_at IS NULL AND status=$6
	RETURNING queued_at, queue_mode, completed_at, first_run_at, deadline_at, active_run_seconds, run_segment_started_at`, n, status, queued, mode, preservePosition, expectedStatus, manualUntil).
		Scan(&queuedAt, &committedMode, &completedAt, &firstRunAt, &deadlineAt, &activeRunSeconds, &segmentStartedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("task %s lifecycle changed before admission (expected status %q)", id, expectedStatus)
	}
	if err != nil {
		return err
	}

	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			state.Status = status
			state.Paused = false
			state.Queued = queued
			state.QueueMode = committedMode
			state.QueuedAt = 0
			if queuedAt.Valid {
				state.QueuedAt = queuedAt.Time.UnixNano()
			}
			state.CompletedAt = 0
			if completedAt.Valid {
				state.CompletedAt = completedAt.Time.Unix()
			}
			state.FirstRunAt = 0
			if firstRunAt.Valid {
				state.FirstRunAt = firstRunAt.Time.Unix()
			}
			state.DeadlineAt = 0
			if deadlineAt.Valid {
				state.DeadlineAt = deadlineAt.Time.Unix()
			}
			state.ActiveRunSeconds = activeRunSeconds
			state.RunSegmentStartedAt = 0
			if segmentStartedAt.Valid {
				state.RunSegmentStartedAt = segmentStartedAt.Time.Unix()
			}
		})
	}
	m.mu.Unlock()
	return nil
}

// ApplyTaskPause atomically removes a task from the admission queue and records
// the user pause. queue_mode is intentionally retained so resuming a never-run
// bootstrap task still performs goal decomposition, but the next enqueue receives
// a new queued_at timestamp and therefore moves to the FIFO tail.
func (m *Manager) ApplyTaskPause(id string) error { return m.ApplyTaskPauseOrigin(id, false) }

func (m *Manager) ApplyTaskPauseOrigin(id string, scheduled bool) error {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return err
	}
	var mode string
	var activeRunSeconds int64
	var segmentStartedAt sql.NullTime
	err = m.pg.QueryRow(`UPDATE tasks
		SET paused=true, queued=false, queued_at=NULL, schedule_paused=$2, schedule_manual_until=NULL,
		    active_run_seconds=active_run_seconds + CASE WHEN run_segment_started_at IS NOT NULL THEN GREATEST(0, FLOOR(EXTRACT(EPOCH FROM (now() - run_segment_started_at)))::bigint) ELSE 0 END,
		    run_segment_started_at=NULL
		WHERE id=$1 AND deleted_at IS NULL AND paused=false
		  AND status NOT IN ('done','failed','timeout')
		RETURNING COALESCE(queue_mode,''), active_run_seconds, run_segment_started_at`, n, scheduled).Scan(&mode, &activeRunSeconds, &segmentStartedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("task %s is unavailable for pause", id)
	}
	if err != nil {
		return err
	}
	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			state.Paused = true
			state.Queued = false
			state.QueuedAt = 0
			state.QueueMode = mode
			state.ActiveRunSeconds = activeRunSeconds
			state.RunSegmentStartedAt = 0
			if segmentStartedAt.Valid {
				state.RunSegmentStartedAt = segmentStartedAt.Time.Unix()
			}
		})
	}
	m.mu.Unlock()
	return nil
}

// EnqueueTask persists the concurrency hold and syncs the in-memory handle.
func (m *Manager) EnqueueTask(id, mode string) error {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return err
	}
	if mode != "bootstrap" && mode != "resume" {
		return fmt.Errorf("invalid queue mode %q", mode)
	}
	var queuedAt time.Time
	var activeRunSeconds int64
	var segmentStartedAt sql.NullTime
	var committedMode string
	err = m.pg.QueryRow(`UPDATE tasks
		SET queued=true,
		    queued_at=CASE WHEN queued THEN COALESCE(queued_at, now()) ELSE now() END,
		    active_run_seconds=active_run_seconds + CASE WHEN run_segment_started_at IS NOT NULL THEN GREATEST(0, FLOOR(EXTRACT(EPOCH FROM (now() - run_segment_started_at)))::bigint) ELSE 0 END,
		    run_segment_started_at=NULL,
		    queue_mode=CASE
		        WHEN queue_mode='bootstrap' OR $2='bootstrap' THEN 'bootstrap'
		        ELSE 'resume'
		    END
		WHERE id=$1 AND deleted_at IS NULL
		RETURNING queued_at, queue_mode, active_run_seconds, run_segment_started_at`, n, mode).Scan(&queuedAt, &committedMode, &activeRunSeconds, &segmentStartedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("task %s is unavailable for enqueue", id)
	}
	if err != nil {
		return err
	}
	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			state.QueuedAt = queuedAt.UnixNano()
			state.Queued = true
			state.QueueMode = committedMode
			state.ActiveRunSeconds = activeRunSeconds
			state.RunSegmentStartedAt = 0
			if segmentStartedAt.Valid {
				state.RunSegmentStartedAt = segmentStartedAt.Time.Unix()
			}
		})
	}
	m.mu.Unlock()
	return nil
}

// StartTaskRunSegment records the start of actual execution, once the engine
// has admitted a task and is about to run planner/worker work.
func (m *Manager) StartTaskRunSegment(id string) error {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return err
	}
	m.mu.RLock()
	if t := m.tasks[id]; t != nil && t.lifecycleSnapshot().RunSegmentStartedAt > 0 {
		m.mu.RUnlock()
		return nil
	}
	m.mu.RUnlock()
	active, started, err := m.pg.StartTaskRunSegment(n)
	if err != nil {
		return err
	}
	if started != nil {
		m.mirrorTaskRuntime(id, active, started)
	}
	return nil
}

// FinalizeTaskRunSegment is idempotent and is used by pause/terminal paths that
// may race with a late engine cancellation.
func (m *Manager) FinalizeTaskRunSegment(id string) error {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return err
	}
	active, started, err := m.pg.FinalizeTaskRunSegment(n)
	if err != nil {
		return err
	}
	m.mirrorTaskRuntime(id, active, started)
	return nil
}

func (m *Manager) mirrorTaskRuntime(id string, active int64, started *time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			state.ActiveRunSeconds = active
			state.RunSegmentStartedAt = unixOrZero(started)
		})
	}
}

func (m *Manager) syncTaskRuntime(id string, n int64) error {
	pt, err := m.pg.GetTask(n)
	if err != nil || pt == nil {
		return err
	}
	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			state.ActiveRunSeconds = pt.ActiveRunSeconds
			state.RunSegmentStartedAt = unixOrZero(pt.RunSegmentStartedAt)
		})
	}
	m.mu.Unlock()
	return nil
}

// DequeueTask removes the concurrency hold. clearMode=false is used when a user
// pauses a queued task so a later resume still knows whether bootstrap is needed.
func (m *Manager) DequeueTask(id string, clearMode bool) error {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return err
	}
	if err := m.pg.Dequeue(n, clearMode); err != nil {
		return err
	}
	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			state.Queued = false
			state.QueuedAt = 0
			if clearMode {
				state.QueueMode = ""
			}
		})
	}
	m.mu.Unlock()
	return nil
}

// TaskStatus returns a task's current in-memory status (empty if unknown).
func (m *Manager) TaskStatus(id string) string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if t := m.tasks[id]; t != nil {
		return t.lifecycleSnapshot().Status
	}
	return ""
}

// StampTaskFirstRun stamps first_run_at + deadline_at on the first real run (idempotent
// in DB) and mirrors deadline_at on the live handle. Returns the deadline unix (0 = 不限).
func (m *Manager) StampTaskFirstRun(id string) (int64, error) {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return 0, err
	}
	m.mu.RLock()
	timeout := 0
	if t := m.tasks[id]; t != nil {
		timeout = t.TimeoutSeconds
	}
	m.mu.RUnlock()
	dl, err := m.pg.StampFirstRun(n, timeout)
	if err != nil {
		return 0, err
	}
	var dlUnix int64
	if dl != nil {
		dlUnix = dl.Unix()
	}
	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			if state.FirstRunAt == 0 {
				state.FirstRunAt = time.Now().Unix()
			}
			state.DeadlineAt = dlUnix
		})
	}
	m.mu.Unlock()
	return dlUnix, nil
}

// SetTaskStatusGuarded sets a TERMINAL status only if the task isn't already terminal
// (resolves the completed↔timeout race — first terminal writer wins). Reflects the
// won status on the live handle. won=false means another terminal already stuck.
func (m *Manager) SetTaskStatusGuarded(id, status string) (won bool, err error) {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return false, err
	}
	active, started, won, err := m.pg.SetTerminalStatusGuardedRuntime(n, status)
	if err != nil || !won {
		return won, err
	}
	// Mirror the committed terminal transition before any optional hydration.
	// This keeps the in-memory clock stopped even if GetTask later fails.
	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			state.Status = status
			state.ActiveRunSeconds = active
			state.RunSegmentStartedAt = unixOrZero(started)
			if pgdb.IsTerminal(status) {
				state.RunSegmentStartedAt = 0
				if state.CompletedAt == 0 {
					state.CompletedAt = time.Now().Unix()
				}
			}
		})
	}
	m.mu.Unlock()
	if err := m.syncTaskRuntime(id, n); err != nil {
		return true, err
	}
	return true, nil
}

// SetTaskStatus persists a task's lifecycle status (e.g. "done") and reflects it
// on the in-memory handle so the derived DTO status shows it without a reload.
func (m *Manager) SetTaskStatus(id, status string) error {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return err
	}
	active, started, err := m.pg.SetStatusRuntime(n, status)
	if err != nil {
		return err
	}
	// Mirror the successful UPDATE immediately. A later GetTask hydration is
	// best-effort and must not reopen a terminal clock in memory.
	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			state.Status = status
			state.ActiveRunSeconds = active
			state.RunSegmentStartedAt = unixOrZero(started)
			if pgdb.IsTerminal(status) {
				state.RunSegmentStartedAt = 0
				if state.CompletedAt == 0 {
					state.CompletedAt = time.Now().Unix()
				}
			} else {
				state.CompletedAt = 0
			}
		})
	}
	m.mu.Unlock()
	if err := m.syncTaskRuntime(id, n); err != nil {
		return err
	}
	return nil
}

// DeleteTask removes a task and optionally its related global data. Traffic has
// no task-id column, so related exchanges are resolved by exact hosts from the
// task's asset rows. Files are staged before the database operation; traffic is
// staged while PostgreSQL excludes asset/anchor writers. Both are restored on a
// database failure and purged only after its commit.
func (m *Manager) DeleteTask(id string, opts DeleteTaskOptions) (DeleteTaskResult, error) {
	return m.DeleteTaskContext(context.Background(), id, opts)
}

// DeleteTaskContext is the shared deletion boundary, including non-HTTP callers.
// Runtime callers first drain Agent execution under the server delete barrier.
// Process teardown is required even when DeleteFiles is false.
func (m *Manager) DeleteTaskContext(ctx context.Context, id string, opts DeleteTaskOptions) (result DeleteTaskResult, err error) {
	result = DeleteTaskResult{Deleted: id}
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return result, err
	}
	registered, err := m.pg.GetTask(n)
	if err != nil {
		return result, err
	}
	if registered == nil {
		m.forgetTask(id, n)
		return result, nil
	}
	roots, err := taskDeleteProcessRoots(m.dir, id, registered.ExplorationID)
	if err != nil {
		return result, err
	}
	registry := &taskproc.Registry{Root: filepath.Join(m.dir, ".process-scopes")}
	stopped, err := prepareTaskDeleteProcesses(ctx, registry, n, roots)
	defer func() {
		var committed *taskDeleteCommittedError
		if err != nil && stopped && !errors.As(err, &committed) {
			err = fmt.Errorf("删除未完成，已停止的后台服务不会自动重启: %w", err)
		}
	}()
	if err != nil {
		return result, err
	}

	var fileStage *taskFileDeleteStage
	if opts.DeleteFiles {
		fileStage, err = stageTaskFiles(m.dir, id, registered.ExplorationID)
		if err != nil {
			return result, err
		}
		result.FilesDeleted = fileStage.deleted
		for _, move := range fileStage.moves {
			roots = append(roots, move.staged)
		}
	}

	var trafficStage *traffic.HostDeleteStage
	prepare := func(p pgdb.TaskDeletePreparation) error {
		// Recheck after file staging and before PostgreSQL removes any row.
		// A late process or a descriptor to renamed data cancels and rolls back.
		if err := ensureTaskDeleteProcessesQuiet(ctx, registry, n, roots); err != nil {
			return err
		}
		if opts.deleteJob != "" {
			var ids []string
			if opts.DeleteTraffic && len(p.TrafficHosts) > 0 {
				if m.traffic == nil {
					return errors.New("流量存储不可用")
				}
				ids, err = m.traffic.SnapshotDeleteIDs(ctx, p.TrafficHosts)
				if err != nil {
					return err
				}
			}
			stage := ""
			if fileStage != nil && fileStage.stageDir != "" {
				stage = filepath.Base(fileStage.stageDir)
			}
			log.Printf("[task-delete] job=%s hosts=%d frozen=%d", opts.deleteJob, len(p.TrafficHosts), len(ids))
			return p.QueueTraffic(opts.deleteJob, stage, ids)
		}
		if opts.DeleteTraffic && m.traffic != nil {
			if len(p.TrafficHosts) == 0 {
				return nil
			}
			trafficStage, err = m.traffic.StageDeleteHostsExact(p.TrafficHosts)
			if err != nil {
				return err
			}
			result.TrafficDeleted = trafficStage.Deleted()
		}
		return nil
	}

	dbResult, err := m.pg.DeleteTaskCascadePrepared(
		n, opts.DeleteAssets, opts.DeleteFindings, opts.DeleteLLMRecords, prepare,
	)
	if err != nil {
		return result, rollbackTaskDelete(err, trafficStage, fileStage)
	}
	result.AssetsDeleted = dbResult.AssetsDeleted
	result.AssetsDetached = dbResult.AssetsDetached
	result.FindingsDeleted = dbResult.FindingsDeleted
	result.LLMRecordsDeleted = dbResult.LLMRecordsDeleted

	// PostgreSQL is now authoritative: finalize the staged external deletion and
	// forget the live task even if a final purge reports an error. Such errors are
	// typed so the HTTP layer can still tear down the task runtime instead of
	// incorrectly reviving a task whose database row is already gone.
	var finalizeErrs []error
	if trafficStage != nil {
		if err := trafficStage.Commit(); err != nil {
			finalizeErrs = append(finalizeErrs, fmt.Errorf("finalize traffic deletion: %w", err))
		}
	}
	if fileStage != nil {
		if err := fileStage.commit(); err != nil {
			finalizeErrs = append(finalizeErrs, fmt.Errorf("finalize task file deletion: %w", err))
		}
	}
	if opts.deleteJob == "" && len(finalizeErrs) == 0 {
		// Async jobs retire markers later, after their last traffic batch.
		if err := registry.Retire(ctx, n); err != nil {
			finalizeErrs = append(finalizeErrs, fmt.Errorf("清理进程登记: %w", err))
		}
	}
	m.forgetTask(id, n)
	if err := errors.Join(finalizeErrs...); err != nil {
		return result, &taskDeleteCommittedError{err: err}
	}
	return result, nil
}

// taskDeleteCommittedError means PostgreSQL deletion succeeded but purging one
// of the recoverable staging directories failed. The task must stay deleted.
type taskDeleteCommittedError struct{ err error }

func (e *taskDeleteCommittedError) Error() string {
	return "task deletion committed; external cleanup incomplete: " + e.err.Error()
}

func (e *taskDeleteCommittedError) Unwrap() error { return e.err }

func rollbackTaskDelete(cause error, trafficStage *traffic.HostDeleteStage, fileStage *taskFileDeleteStage) error {
	errs := []error{cause}
	// Reverse the preparation order. Both restorations are attempted even if the
	// first one fails, and errors.Join preserves the original PostgreSQL error.
	if trafficStage != nil {
		if err := trafficStage.Rollback(); err != nil {
			errs = append(errs, fmt.Errorf("restore traffic after task delete failure: %w", err))
		}
	}
	if fileStage != nil {
		if err := fileStage.rollback(); err != nil {
			errs = append(errs, fmt.Errorf("restore task files after task delete failure: %w", err))
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) forgetTask(id string, numericID int64) {
	m.mu.Lock()
	delete(m.tasks, id)
	for _, task := range m.tasks {
		task.updateLifecycle(func(state *taskLifecycleState) {
			kept := make([]int64, 0, len(state.SourceTaskIDs))
			for _, sourceID := range state.SourceTaskIDs {
				if sourceID != numericID {
					kept = append(kept, sourceID)
				}
			}
			state.SourceTaskIDs = kept
		})
	}
	if m.active == id {
		m.active = ""
		for _, t := range m.tasks {
			m.active = t.ID
			break
		}
	}
	m.mu.Unlock()
}

type stagedTaskPath struct {
	source string
	staged string
}

type taskFileDeleteStage struct {
	stageDir string
	moves    []stagedTaskPath
	deleted  bool
	done     bool
}

// stageTaskFiles atomically renames the task workspace and owned transcripts to
// a same-filesystem staging directory. The trailing dash in the transcript
// prefix is significant: exploration 12 must not match exploration 123.
func stageTaskFiles(dataDir, taskID string, explorationID int64) (*taskFileDeleteStage, error) {
	stage := &taskFileDeleteStage{}
	var targets []string
	taskDir := filepath.Join(dataDir, "tasks", taskID)
	if _, err := os.Lstat(taskDir); err == nil {
		targets = append(targets, taskDir)
	} else if !os.IsNotExist(err) {
		return nil, err
	}

	transcriptDir := filepath.Join(dataDir, "transcripts")
	entries, err := os.ReadDir(transcriptDir)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, err
		}
		entries = nil
	}
	prefix := fmt.Sprintf("exp%d-", explorationID)
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || (!entry.IsDir() && !strings.HasSuffix(name, ".jsonl")) {
			continue
		}
		targets = append(targets, filepath.Join(transcriptDir, name))
	}
	if len(targets) == 0 {
		stage.done = true
		return stage, nil
	}

	parent := filepath.Join(dataDir, ".delete-staging")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, err
	}
	stage.stageDir, err = os.MkdirTemp(parent, "task-"+taskID+"-")
	if err != nil {
		return nil, err
	}
	for _, source := range targets {
		staged := filepath.Join(stage.stageDir, fmt.Sprintf("%d-%s", len(stage.moves), filepath.Base(source)))
		if err := os.Rename(source, staged); err != nil {
			cause := fmt.Errorf("stage task file %s: %w", source, err)
			if restoreErr := stage.rollback(); restoreErr != nil {
				return nil, errors.Join(cause, fmt.Errorf("restore partially staged task files: %w", restoreErr))
			}
			return nil, cause
		}
		stage.moves = append(stage.moves, stagedTaskPath{source: source, staged: staged})
	}
	stage.deleted = true
	return stage, nil
}

func (s *taskFileDeleteStage) commit() error {
	if s == nil || s.done {
		return nil
	}
	err := os.RemoveAll(s.stageDir)
	s.done = true
	return err
}

func (s *taskFileDeleteStage) rollback() error {
	if s == nil || s.done {
		return nil
	}
	var errs []error
	for i := len(s.moves) - 1; i >= 0; i-- {
		move := s.moves[i]
		if _, err := os.Lstat(move.source); err == nil {
			errs = append(errs, fmt.Errorf("restore destination already exists: %s", move.source))
			continue
		} else if !os.IsNotExist(err) {
			errs = append(errs, fmt.Errorf("inspect restore destination %s: %w", move.source, err))
			continue
		}
		if err := os.MkdirAll(filepath.Dir(move.source), 0o755); err != nil {
			errs = append(errs, fmt.Errorf("create restore parent for %s: %w", move.source, err))
			continue
		}
		if err := os.Rename(move.staged, move.source); err != nil {
			errs = append(errs, fmt.Errorf("restore %s: %w", move.source, err))
		}
	}
	if len(errs) == 0 && s.stageDir != "" {
		if err := os.RemoveAll(s.stageDir); err != nil {
			errs = append(errs, fmt.Errorf("remove task file stage: %w", err))
		}
	}
	s.done = true
	return errors.Join(errs...)
}

// deleteTaskFiles retains the standalone helper contract used by focused tests.
func deleteTaskFiles(dataDir, taskID string, explorationID int64) (bool, error) {
	stage, err := stageTaskFiles(dataDir, taskID, explorationID)
	if err != nil {
		return false, err
	}
	deleted := stage.deleted
	if err := stage.commit(); err != nil {
		return deleted, err
	}
	return deleted, nil
}

func (m *Manager) Task(id string) (*Task, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	t, ok := m.tasks[id]
	return t, ok
}

// ActiveTask returns the currently active task (or nil).
func (m *Manager) ActiveTask() *Task {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.active == "" {
		return nil
	}
	return m.tasks[m.active]
}

// SetActive switches the active task. Returns false if the id is unknown.
func (m *Manager) SetActive(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.tasks[id]; !ok {
		return false
	}
	m.active = id
	return true
}

func (m *Manager) ResolveTask(id string) *Task {
	if id == "" || id == "active" {
		return m.ActiveTask()
	}
	t, _ := m.Task(id)
	return t
}

func (m *Manager) List() []*Task {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Task, 0, len(m.tasks))
	for _, t := range m.tasks {
		out = append(out, t)
	}
	// 置顶任务优先，组内按置顶时间倒序；普通任务按 id 倒序。m.tasks 是 map，
	// 每次轮询都必须重排，id 则为同刻创建任务提供稳定且唯一的兜底顺序。
	sort.Slice(out, func(i, j int) bool {
		iState := out[i].lifecycleSnapshot()
		jState := out[j].lifecycleSnapshot()
		if (iState.PinnedAt > 0) != (jState.PinnedAt > 0) {
			return iState.PinnedAt > 0
		}
		if iState.PinnedAt != jState.PinnedAt {
			return iState.PinnedAt > jState.PinnedAt
		}
		ai, _ := strconv.ParseInt(out[i].ID, 10, 64)
		aj, _ := strconv.ParseInt(out[j].ID, 10, 64)
		return ai > aj
	})
	return out
}

// Notify signals that the asset/exploration graph changed (debounced consumer
// wakes the planner). Non-blocking.
func (t *Task) Notify() {
	select {
	case t.notify <- struct{}{}:
	default:
	}
}

// NotifyDone is Notify plus a hint: a worker just finished intentID and that is
// what triggered this wake-up. The planner reads the accumulated triggers next
// round so it can spell out which intent finished (+ its output). Events pile up
// (debounce) until the round drains them via drainTriggers.
func (t *Task) NotifyDone(intentID int64) {
	if intentID > 0 {
		t.trigMu.Lock()
		t.pendingTriggers = append(t.pendingTriggers, agent.TriggerEvent{Kind: "done", IntentID: intentID})
		t.trigMu.Unlock()
	}
	t.Notify()
}

// NotifyFinding records that a worker reported a finding on intentID (summary),
// then wakes the planner — so the round spells out which intent found what.
func (t *Task) NotifyFinding(intentID int64, summary string) {
	t.trigMu.Lock()
	t.pendingTriggers = append(t.pendingTriggers, agent.TriggerEvent{Kind: "finding", IntentID: intentID, Detail: summary})
	t.trigMu.Unlock()
	t.Notify()
}

// NotifyGoal records that one OR MORE goals were added in a single set_goals call —
// by the human via the main agent — then wakes the planner, so the next round spells
// out "人新增了 N 个目标：…" instead of the planner having to spot new open goals in
// the overview. One call → one trigger event (set_goals 的一次批量算一条，不逐条刷屏).
// The event survives an early-returning terminal round (drain happens after the gate),
// so a set_goals that revives a done task still surfaces it once the task is running.
func (t *Task) NotifyGoal(texts []string) {
	if len(texts) == 0 {
		return
	}
	t.trigMu.Lock()
	t.pendingTriggers = append(t.pendingTriggers, agent.TriggerEvent{Kind: "goal", Goals: texts})
	t.trigMu.Unlock()
	t.Notify()
}

// NotifyHint records that one OR MORE hints were added in a single add_hint call —
// by the human via the main agent, or by cross-task orchestration — then wakes the
// planner, so the next round is told "人新增了 N 条战略提示：…" and looks at them
// directly instead of having to spot the new hint folded into the graph overview.
// One call → one trigger event (a batched add_hint counts as one, not one per hint).
func (t *Task) NotifyHint(texts []string) {
	if len(texts) == 0 {
		return
	}
	t.trigMu.Lock()
	t.pendingTriggers = append(t.pendingTriggers, agent.TriggerEvent{Kind: "hint", Hints: texts})
	t.trigMu.Unlock()
	t.Notify()
}

// NotifyGoalDeleted records that the human deleted a goal (via 总览的目标管理), then
// wakes the planner so the next round spells out which goal was removed. The event
// survives an early-returning terminal round (drain happens after the gate).
func (t *Task) NotifyGoalDeleted(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	t.trigMu.Lock()
	t.pendingTriggers = append(t.pendingTriggers, agent.TriggerEvent{Kind: "goal_deleted", Detail: text})
	t.trigMu.Unlock()
	t.Notify()
}

// NotifyGoalEdited records that the human edited a goal (via 总览的目标管理), then wakes
// the planner so the next round spells out the old→new change. The event survives an
// early-returning terminal round (drain happens after the gate).
func (t *Task) NotifyGoalEdited(oldText, newText string) {
	oldText, newText = strings.TrimSpace(oldText), strings.TrimSpace(newText)
	if newText == "" {
		return
	}
	t.trigMu.Lock()
	t.pendingTriggers = append(t.pendingTriggers, agent.TriggerEvent{Kind: "goal_edited", OldGoal: oldText, NewGoal: newText})
	t.trigMu.Unlock()
	t.Notify()
}

// NotifyCancelled records that the human deleted intentID (reason = 删除原因), then
// wakes the planner so the next round spells out which intent was removed and why.
// summary is the intent's text captured before deletion — needed for hard delete,
// where the node is gone by the time the planner reads the trigger. Applies to both
// soft (state='deleted') and hard (physical cascade) delete.
func (t *Task) NotifyCancelled(intentID int64, summary, reason string) {
	if intentID > 0 {
		t.trigMu.Lock()
		t.pendingTriggers = append(t.pendingTriggers, agent.TriggerEvent{Kind: "cancelled", IntentID: intentID, Summary: summary, Detail: reason})
		t.trigMu.Unlock()
	}
	t.Notify()
}

// drainTriggers returns and clears the trigger events accumulated since the last round.
func (t *Task) drainTriggers() []agent.TriggerEvent {
	t.trigMu.Lock()
	defer t.trigMu.Unlock()
	ev := t.pendingTriggers
	t.pendingTriggers = nil
	return ev
}
