package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	actool "github.com/Autumn-27/norma/tool"
	"mvdan.cc/sh/v3/syntax"
)

const (
	// workerShellReserve is how much wall-clock budget must remain before a
	// worker may start another Bash command. The tail is reserved for the
	// settlement wrap-up (record_fact / report_finding / final summary).
	workerShellReserve = 3 * time.Minute
	// workerMaxSleepSeconds is the longest literal `sleep N` a worker may run in
	// one Bash call. Long sleeps/poll loops used to burn a whole 20-minute run.
	workerMaxSleepSeconds = 30
)

type shellBudgetKey struct{}

// withShellBudget attaches the wall-clock deadline of one worker run to ctx.
// newGuardedSession reads it and wraps only the worker's Bash tool.
func withShellBudget(ctx context.Context, budget time.Duration) context.Context {
	if budget <= 0 {
		return ctx
	}
	return context.WithValue(ctx, shellBudgetKey{}, time.Now().Add(budget))
}

func shellBudgetFrom(ctx context.Context) (time.Time, bool) {
	t, ok := ctx.Value(shellBudgetKey{}).(time.Time)
	return t, ok && !t.IsZero()
}

// shellBudgetGuardTool wraps the SDK Bash tool for worker runs. It blocks two
// patterns that reliably consumed an entire run budget:
//   - starting another command when less than workerShellReserve remains
//     (the model must write back and settle instead);
//   - literal sleeps longer than workerMaxSleepSeconds (e.g. sleep 240/300).
type shellBudgetGuardTool struct {
	actool.CoreTool
	deadline time.Time
}

func (t shellBudgetGuardTool) AcceptsRawInput() bool {
	raw, ok := t.CoreTool.(interface{ AcceptsRawInput() bool })
	return ok && raw.AcceptsRawInput()
}

func (t shellBudgetGuardTool) Call(ctx context.Context, input json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
	if !t.deadline.IsZero() {
		if rem := time.Until(t.deadline); rem <= workerShellReserve {
			if rem < 0 {
				rem = 0
			}
			return actool.Errorf(fmt.Sprintf("工具未执行：本次运行的墙钟预算只剩 %s（不足 3 分钟收尾保留）。不要再启动新的命令/探测；请立即用 record_fact / insert_assets / report_finding 写回已确认内容，再用一句话总结收尾。", rem.Round(time.Second))), nil
		}
	}
	var in struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(input, &in); err == nil && in.Command != "" {
		if secs, ok := longestLiteralSleepSeconds(in.Command); ok && secs > workerMaxSleepSeconds {
			return actool.Errorf(fmt.Sprintf("工具未执行：命令含 sleep %d 秒，超过单次 sleep 30 秒上限（长等待/轮询会把运行预算耗光）。长任务请放目标机后台并写进度 fact 后结束本轮；需要等待时单次 sleep 不超过 30 秒。", secs)), nil
		}
	}
	return t.CoreTool.Call(ctx, input, tc)
}

var (
	bashFirewallCommandRe = regexp.MustCompile(`(?i)\b(iptables|ip6tables|iptables-restore|iptables-legacy|iptables-nft|nft|ufw|ipset)\b`)
	bashNoProxyFlagRe     = regexp.MustCompile(`(?i)(^|\s)(--noproxy|--no-proxy)(\s|=|$)`)
)

// bashPolicyGuardTool wraps every agent's Bash tool with non-negotiable
// egress-protection rules:
//   - agents must never modify firewall/routing state (NAXIA_EGRESS belongs
//     to the platform process only);
//   - agents must never disable the proxy (--noproxy / --no-proxy);
//   - local DNS tools (dig/nslookup/host/resolvectl/getent hosts) are refused:
//     Docker's embedded resolver forwards via the host resolver, so a local
//     lookup can expose the platform IP to the queried domain's DNS server.
//     Agents must use DoH through the platform proxy instead.
type bashPolicyGuardTool struct {
	actool.CoreTool
}

func (t bashPolicyGuardTool) AcceptsRawInput() bool {
	raw, ok := t.CoreTool.(interface{ AcceptsRawInput() bool })
	return ok && raw.AcceptsRawInput()
}

func (t bashPolicyGuardTool) Call(ctx context.Context, input json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
	var in struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(input, &in); err == nil && strings.TrimSpace(in.Command) != "" {
		if reason := blockedBashCommandReason(in.Command); reason != "" {
			return actool.Errorf("工具未执行：" + reason), nil
		}
	}
	return t.CoreTool.Call(ctx, input, tc)
}

func blockedBashCommandReason(command string) string {
	command = strings.TrimSpace(command)
	if command == "" {
		return ""
	}
	if m := bashFirewallCommandRe.FindString(command); m != "" {
		return fmt.Sprintf("命令包含防火墙/网络规则修改工具 %q，平台禁止 Agent 修改 iptables/nft/ufw 或其他防火墙规则（出口白名单只由平台进程维护）", m)
	}
	if bashNoProxyFlagRe.MatchString(command) {
		return "命令使用 --noproxy / --no-proxy 绕过平台强制代理，违反防泄漏约束"
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		return ""
	}
	var reason string
	syntax.Walk(file, func(node syntax.Node) bool {
		if reason != "" {
			return false
		}
		call, ok := node.(*syntax.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		name := call.Args[0].Lit()
		switch name {
		case "dig", "nslookup", "host", "resolvectl":
			reason = fmt.Sprintf("禁止在容器内使用本地 DNS 工具 %q（查询会经宿主机解析器发出，可能暴露平台 IP）；请改用经平台代理的 DoH，例如 curl -sS -m 10 'https://dns.google/resolve?name=DOMAIN&type=A'", name)
			return false
		case "getent":
			for _, arg := range call.Args[1:] {
				switch arg.Lit() {
				case "hosts", "ahosts", "ahostsv4", "ahostsv6", "gethostbyname", "gethostbyname2", "gethostbyaddr":
					reason = "禁止使用 getent 做本地 DNS 解析（查询会经宿主机解析器发出，可能暴露平台 IP）；本地用户/组查询（getent passwd 等）不受影响，域名解析请改用经平台代理的 DoH"
					return false
				}
			}
		}
		return true
	})
	return reason
}

// longestLiteralSleepSeconds parses a shell command and returns the largest
// literal duration passed to `sleep`. It deliberately ignores variables,
// arithmetic and other non-literal forms (those stay the prompt's job).
func longestLiteralSleepSeconds(command string) (int, bool) {
	command = strings.TrimSpace(command)
	if command == "" {
		return 0, false
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		return 0, false
	}
	maxSecs := -1
	syntax.Walk(file, func(node syntax.Node) bool {
		call, ok := node.(*syntax.CallExpr)
		if !ok || len(call.Args) < 2 {
			return true
		}
		if call.Args[0].Lit() != "sleep" {
			return true
		}
		for _, arg := range call.Args[1:] {
			lit := arg.Lit()
			if lit == "" || strings.HasPrefix(lit, "-") {
				continue
			}
			if secs, ok := literalSleepSeconds(lit); ok && secs > maxSecs {
				maxSecs = secs
			}
			break
		}
		return true
	})
	if maxSecs < 0 {
		return 0, false
	}
	return maxSecs, true
}

// literalSleepSeconds parses the numeric argument forms accepted by GNU sleep
// that are relevant here: plain seconds plus s/m/h/d suffixes.
func literalSleepSeconds(tok string) (int, bool) {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return 0, false
	}
	mult := 1.0
	switch tok[len(tok)-1] {
	case 's', 'S':
		tok = tok[:len(tok)-1]
	case 'm', 'M':
		mult = 60
		tok = tok[:len(tok)-1]
	case 'h', 'H':
		mult = 3600
		tok = tok[:len(tok)-1]
	case 'd', 'D':
		mult = 86400
		tok = tok[:len(tok)-1]
	}
	v, err := strconv.ParseFloat(tok, 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return int(math.Ceil(v * mult)), true
}
