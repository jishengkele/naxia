package server

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jishengkele/naxia/traffic"
)

// Defaults for the landing-proxy watchdog. Exposed as vars so tests can shrink
// them; the shipped values come from the operator's requirement: "落地代理失联
// 60 秒就够了".
var (
	egressProbeInterval = 15 * time.Second // how often to check the proxy
	egressProbeGrace    = 60 * time.Second // how long an outage may last before tasks stop
	egressProbeTimeout  = 8 * time.Second  // per-probe timeout
	// egressProbeURL is fetched THROUGH the landing proxy. A tiny, stable endpoint
	// is best; the response body is irrelevant, only "did the proxy carry it".
	egressProbeURL = "https://api.ipify.org/"
)

// egressMonitor is the pure state machine behind the watchdog: feed it probe
// results and it tells you when the outage has lasted long enough to act on.
// Kept separate from Server so the timing logic is unit-testable without a
// database, an engine or a real proxy.
type egressMonitor struct {
	grace time.Duration

	downFrom time.Time
	healthy  bool
	lastErr  string
	stopped  bool // tasks already stopped for this outage
}

func newEgressMonitor(grace time.Duration) *egressMonitor {
	return &egressMonitor{grace: grace, healthy: true}
}

// Observe feeds one probe result (err == nil means the proxy carried it).
// It returns the outage duration when the grace window has just been crossed and
// tasks must be stopped; otherwise (0, false).
func (m *egressMonitor) Observe(now time.Time, err error) (time.Duration, bool) {
	if err == nil {
		m.downFrom = time.Time{}
		m.healthy = true
		m.lastErr = ""
		m.stopped = false
		return 0, false
	}
	m.healthy = false
	m.lastErr = err.Error()
	if m.downFrom.IsZero() {
		m.downFrom = now
	}
	elapsed := now.Sub(m.downFrom)
	if elapsed < m.grace || m.stopped {
		return elapsed, false
	}
	m.stopped = true
	return elapsed, true
}

// Reset clears state (used when force_proxy is switched off).
func (m *egressMonitor) Reset() {
	m.downFrom = time.Time{}
	m.healthy = true
	m.lastErr = ""
	m.stopped = false
}

// Health returns a snapshot for the UI/diagnostics.
func (m *egressMonitor) Health() (healthy bool, downFor time.Duration, lastErr string) {
	if m.healthy || m.downFrom.IsZero() {
		return m.healthy, 0, m.lastErr
	}
	return false, time.Since(m.downFrom), m.lastErr
}

// EgressWatchdog probes the landing proxy on a timer and stops every running task
// once the proxy has been unreachable for longer than the grace window.
//
// 为什么要停任务而不是让它自己报错：force_proxy 下网络层只放行代理，代理挂了以后
// 所有工具调用都会失败；如果继续跑，agent 会不断重试、消耗 token 并写出一堆
// 无意义的失败事实。停掉任务、保留现场，等代理恢复后由人决定是否继续，更省也更安全。
type EgressWatchdog struct {
	s      *Server
	mon    *egressMonitor
	client *http.Client

	stopOnce sync.Once
	stopCh   chan struct{}
	done     chan struct{}
}

// startEgressWatchdog launches the supervisor. Safe to call once per Server.
func (s *Server) startEgressWatchdog() *EgressWatchdog {
	w := &EgressWatchdog{
		s:      s,
		mon:    newEgressMonitor(egressProbeGrace),
		stopCh: make(chan struct{}),
		done:   make(chan struct{}),
	}
	go w.run()
	return w
}

func (w *EgressWatchdog) run() {
	defer close(w.done)
	t := time.NewTicker(egressProbeInterval)
	defer t.Stop()
	// 启动后先探一次，避免"刚开就漏 15 秒"。
	w.tick()
	for {
		select {
		case <-w.stopCh:
			return
		case <-t.C:
			w.tick()
		}
	}
}

func (w *EgressWatchdog) Stop() {
	w.stopOnce.Do(func() { close(w.stopCh) })
	<-w.done
}

func (w *EgressWatchdog) tick() {
	if w.s == nil || w.s.m == nil {
		return
	}
	if !w.s.m.ForceProxyOnly() {
		// 非强制模式：状态清零，不干预。
		if !w.mon.healthy {
			w.mon.Reset()
		}
		return
	}
	err := w.probeAll()
	elapsed, shouldStop := w.mon.Observe(time.Now(), err)
	if !shouldStop {
		return
	}
	w.stopAllTasks(elapsed, err)
}

// probe fetches a small URL THROUGH the landing proxy. It deliberately does not
// use ProxyAddr(): under capture the agent path goes through the local MITM, but
// the watchdog needs to know whether the *landing* proxy itself is alive.
// probeAll 逐条探测代理池，并把结果写回运行态。
//
// 只要有一条健康就返回 nil——多节点的意义正在于此：某条挂了由下一条顶上，看门狗
// 不该因为单条失败而停机；只有全部不可用时才返回错误，交给宽限期与停任务逻辑。
func (w *EgressWatchdog) probeAll() error {
	m := w.s.m
	proxies := m.GlobalProxies()
	if len(proxies) == 0 {
		if raw := m.GlobalProxy(); raw != "" {
			proxies = []string{raw}
		} else {
			return fmt.Errorf("未配置全局代理")
		}
	}
	var errs []string
	healthy := 0
	for _, raw := range proxies {
		exitIP, err := probeProxyEgress(raw)
		if m.markProxyProbe(raw, err == nil, exitIP, err) {
			// 生效节点换了：白名单已覆盖全部候选，这里补上 MITM 上游与规则下发，
			// 让接下来的一次请求就走新出口。
			m.syncTrafficUpstream()
			m.applyEgressPolicy()
			log.Printf("[egress] 已切换到可用代理: %s（出口 %s）", raw, orNone(exitIP))
		}
		if err != nil {
			errs = append(errs, raw+" -> "+err.Error())
			continue
		}
		healthy++
	}
	if healthy > 0 {
		return nil
	}
	return fmt.Errorf("全部 %d 条代理均不可用：%s", len(proxies), strings.Join(errs, "；"))
}

// probeProxyEgress 经一条代理取出口 IP。与看门狗使用同一个探测端点。
func probeProxyEgress(raw string) (string, error) {
	u, err := traffic.ValidateProxyURL(raw)
	if err != nil {
		return "", err
	}
	client := &http.Client{
		Timeout: egressProbeTimeout,
		Transport: &http.Transport{
			Proxy:           http.ProxyURL(u),
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Get(egressProbeURL)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode >= 500 {
		return "", fmt.Errorf("代理回源异常: HTTP %d", resp.StatusCode)
	}
	var payload struct {
		IP string `json:"ip"`
	}
	if err := json.Unmarshal(body, &payload); err == nil {
		return strings.TrimSpace(payload.IP), nil
	}
	return "", nil
}

// stopAllTasks pauses every currently-running task with a clear reason. It never
// resumes them automatically: after the proxy comes back the operator decides.
func (w *EgressWatchdog) stopAllTasks(elapsed time.Duration, cause error) {
	reason := fmt.Sprintf(
		"全部落地代理失联 %s（阈值 %s），已停止任务以免流量改从平台本机出口：%v",
		elapsed.Round(time.Second), egressProbeGrace, cause)
	log.Printf("[egress] %s", reason)
	for _, t := range w.s.m.List() {
		if t == nil || !w.s.engine.Started(t.ID) || w.s.engine.IsPaused(t.ID) {
			continue
		}
		if err := w.s.m.SetTaskPaused(t.ID, true); err != nil {
			log.Printf("[egress] 暂停任务 %s 落库失败: %v", t.ID, err)
			continue
		}
		w.s.engine.Pause(t.ID, fmt.Errorf("%s", reason))
		log.Printf("[egress] 任务 %s 已停止（等待落地代理恢复后手动继续）", t.ID)
	}
}
