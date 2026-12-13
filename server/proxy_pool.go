package server

// proxy_pool.go —— 全局代理的多节点池：健康探测、故障转移、全灭停任务。
//
// 旧的 settings.global_proxy 只放一个 URL：那条线一挂，整个平台的外网能力同时
// 消失，operator 只能手工换地址、重启。改成池之后：
//   * 一行一个代理地址，顺序即优先级；
//   * 探活器逐条探测，把"当前生效"指向第一条健康的；
//   * 切换当场生效：防火墙白名单预先覆盖所有候选，MITM 上游与订阅订阅同步刷新，
//     应用层不会被瞬时的 REJECT 打断；
//   * 全部不可用时沿用既有看门狗语义（宽限期后停掉所有任务），绝不回落到本机 IP。

import (
	"log"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jishengkele/naxia/traffic"
)

// ProxyNodeView 是给前端的一条代理节点视图。
type ProxyNodeView struct {
	URL       string `json:"url"`
	Healthy   bool   `json:"healthy"`
	ExitIP    string `json:"exit_ip,omitempty"`
	Error     string `json:"error,omitempty"`
	CheckedAt int64  `json:"checked_at,omitempty"`
	Selected  bool   `json:"selected"`
	// failStreak 连续失败轮数：达到 egressProbeFailStreak 才翻成不健康。
	// 不导出到 JSON——这是抑制抖动的内部计数，不是给操作者看的字段。
	failStreak int `json:"-"`
}

// proxyPool 是全局代理的运行态。顺序即优先级：第一条健康的胜出。
type proxyPool struct {
	mu     sync.RWMutex
	nodes  []*ProxyNodeView
	active string
	probed bool
}

// parseProxyList 接受换行/逗号/分号分隔的代理地址，逐条校验，去重保序。
// 非法条目直接丢弃并记日志：一条写错的地址不该让整个池失效。
func parseProxyList(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		switch r {
		case '\n', '\r', ',', ';', '\t':
			return true
		}
		return false
	})
	seen := make(map[string]struct{}, len(fields))
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		u := strings.TrimSpace(f)
		if u == "" {
			continue
		}
		if _, err := traffic.ValidateProxyURL(u); err != nil {
			log.Printf("[proxy] 忽略非法代理地址 %q: %v", u, err)
			continue
		}
		if _, dup := seen[u]; dup {
			continue
		}
		seen[u] = struct{}{}
		out = append(out, u)
	}
	return out
}

// GlobalProxies 返回配置的全部代理地址（顺序即优先级）。
func (m *Manager) GlobalProxies() []string {
	if m == nil {
		return nil
	}
	m.proxies.mu.RLock()
	defer m.proxies.mu.RUnlock()
	out := make([]string, 0, len(m.proxies.nodes))
	for _, n := range m.proxies.nodes {
		out = append(out, n.URL)
	}
	return out
}

// ProxyNodes 返回带健康状态的节点视图，供设置页展示。
func (m *Manager) ProxyNodes() []ProxyNodeView {
	if m == nil {
		return nil
	}
	m.proxies.mu.RLock()
	defer m.proxies.mu.RUnlock()
	out := make([]ProxyNodeView, 0, len(m.proxies.nodes))
	for _, n := range m.proxies.nodes {
		v := *n
		v.Selected = n.URL == m.proxies.active
		out = append(out, v)
	}
	return out
}

// SetGlobalProxies 写入池并重新下发出口策略。列表为空表示"没有可用出口"。
func (m *Manager) SetGlobalProxies(list []string) {
	m.proxies.mu.Lock()
	prevActive := m.proxies.active
	nodes := make([]*ProxyNodeView, 0, len(list))
	old := make(map[string]*ProxyNodeView, len(m.proxies.nodes))
	for _, n := range m.proxies.nodes {
		old[n.URL] = n
	}
	for _, u := range list {
		if n, ok := old[u]; ok {
			nodes = append(nodes, n)
			continue
		}
		nodes = append(nodes, &ProxyNodeView{URL: u})
	}
	m.proxies.nodes = nodes
	m.proxies.active = ""
	for _, n := range nodes {
		if n.Healthy {
			m.proxies.active = n.URL
			break
		}
	}
	if m.proxies.active == "" && len(nodes) > 0 {
		// 还没探测过：先按第一条顶上，避免首次启动就没有出口。
		m.proxies.active = nodes[0].URL
	}
	active := m.proxies.active
	m.proxies.mu.Unlock()
	// m.globalProxy 是"当前生效那一条"的历史入口（防火墙、agent 环境变量、自检都读它）。
	m.mu.Lock()
	m.globalProxy = active
	m.mu.Unlock()
	if active != prevActive {
		m.applyEgressPolicy()
		m.syncTrafficUpstream()
		log.Printf("[proxy] 全局代理池已更新（%d 条），当前生效: %s", len(nodes), orNone(active))
	}
}

func orNone(s string) string {
	if s == "" {
		return "(无)"
	}
	return s
}

// markProxyProbe 记录一条节点的探测结果；返回"当前生效"是否发生变化。
func (m *Manager) markProxyProbe(raw string, ok bool, exitIP string, probedErr error) bool {
	m.proxies.mu.Lock()
	defer m.proxies.mu.Unlock()
	var node *ProxyNodeView
	for _, n := range m.proxies.nodes {
		if n.URL == raw {
			node = n
			break
		}
	}
	if node == nil {
		return false
	}
	node.CheckedAt = time.Now().Unix()
	if ok {
		node.failStreak = 0
		node.Healthy = true
		node.ExitIP = exitIP
		node.Error = ""
	} else {
		// 单轮超时只更新错误文本，不动健康位：境外落地一次 TLS 握手慢不该把
		// 节点判死，更不该让 allowlist/生效地址跟着来回切。
		node.failStreak++
		node.Error = ""
		if probedErr != nil {
			node.Error = probedErr.Error()
		}
		if node.failStreak >= egressProbeFailStreak {
			node.Healthy = false
		}
	}
	m.proxies.probed = true
	prev := m.proxies.active
	best := ""
	for _, n := range m.proxies.nodes {
		if n.Healthy {
			best = n.URL
			break
		}
	}
	if best == "" {
		// 全都不健康时不动 active：让看门狗按它自己的宽限期与停任务逻辑处理，
		// 中间态的抖动不该立刻改写生效地址。
		return false
	}
	m.proxies.active = best
	return best != prev
}

// anyProxyHealthy 报告池里是否至少有一条可用。未配置任何代理时为 false。
func (m *Manager) anyProxyHealthy() bool {
	m.proxies.mu.RLock()
	defer m.proxies.mu.RUnlock()
	for _, n := range m.proxies.nodes {
		if n.Healthy {
			return true
		}
	}
	return false
}

// ProbeProxiesNow 立即探测一轮代理池。设置保存后调用，让界面马上看到健康状态，
// 不必等看门狗的下一个 tick（15s）。
func (m *Manager) ProbeProxiesNow() {
	list := m.GlobalProxies()
	for _, raw := range list {
		exitIP, err := probeProxyEgress(raw)
		if m.markProxyProbe(raw, err == nil, exitIP, err) {
			m.syncTrafficUpstream()
			m.applyEgressPolicy()
			log.Printf("[proxy] 已切换到可用代理: %s（出口 %s）", raw, orNone(exitIP))
		}
	}
}

// GlobalProxyHosts 返回所有配置节点的 host:port（给防火墙与日志用）。
func (m *Manager) GlobalProxyHosts() []string {
	list := m.GlobalProxies()
	out := make([]string, 0, len(list))
	for _, raw := range list {
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
			port := u.Port()
			if port == "" {
				port = defaultSchemePort(u.Scheme)
			}
			out = append(out, u.Hostname()+":"+port)
		}
	}
	sort.Strings(out)
	return out
}
