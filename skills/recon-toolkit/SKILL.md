---
name: recon-toolkit
description: 侦察工具链：DNS 批量解析、端口发现、TLS 证书/指纹、CDN/源站判定、ASN 测绘、子域排列爆破与带外 OOB 验证（dnsx/naabu/tlsx/cdncheck/asnmap/alterx/interactsh-client）。
---

# Recon Toolkit（v1.0.54 预装）

用于把侦察从“逐个 curl”升级为可批量、可验证的流水线。所有命令都在平台容器内运行；
**强制代理模式下，目标流量只允许走平台出口代理**。工具默认继承
`HTTP_PROXY/HTTPS_PROXY=http://127.0.0.1:8788`，若某工具不读环境变量，先看
`<tool> -h` 的 proxy 参数并指向 `http://127.0.0.1:8788`；先用 1 个目标验证能拿到结果，
再批量。**禁止 `--noproxy`、禁止原生 UDP/53 DNS（会被 NAXIA_EGRESS REJECT）。**

## 工具与常用命令

### dnsx（批量 DNS 解析，A/AAAA/CNAME/PTR）
```bash
dnsx -l subs.txt -a -aaaa -cname -resp -silent -t 50
dnsx -l ips.txt -ptr -resp -silent
```
若解析被容器 DNS 策略挡住，改用 `httpx` 的 DoH（`dns.google/resolve` /
`cloudflare-dns.com/dns-query`）；不要改 `/etc/resolv.conf` 绕过。

### naabu（端口发现；只做 connect/代理可达的扫描）
```bash
naabu -l ips.txt -p 80,443,8080,8443,22,3389 -silent -rate 100
naabu -h | grep -i proxy    # 确认本版本代理参数后，显式指向 http://127.0.0.1:8788
```
SYN 原始 socket 扫描在强制代理下会被拒；只使用代理可承载的 connect 模式，
不要用 masscan/zmap。

### tlsx（TLS 证书、SAN、版本）
```bash
tlsx -l hosts.txt -silent -san -cn -tls-version -expired
```
结果只做资产/归属/暴露面证据；**经 MITM 录制的证书是平台 mitmproxy 证书，不能当目标真实证书**。

### cdncheck（CDN 与真实源站判定）
```bash
cdncheck -l hosts.txt -resp -silent
cdncheck -l hosts.txt -cdn -resp -silent
```
判定为 CDN 后去找历史解析/未走 CDN 的子域/收件 MX/SPF 等源站线索。

### asnmap（ASN / 网段测绘）
```bash
asnmap -a AS12345 -silent
asnmap -d example.com -silent
```
只用于已登记资产或明确归属的目标范围；发现的新网段必须先 `add_task_scope` 并写明归属证据，
不得直接对无归属段发包。

### alterx（子域排列组合候选）
```bash
alterx -l known_subs.txt -silent -limit 5000 | dnsx -a -resp -silent
```
输出只保留有解析的候选；原始候选过大时先 `head` 控制规模，避免无意义请求。

### interactsh-client（OOB 带外验证）
```bash
timeout 180 interactsh-client -json -o oob.jsonl >/tmp/oob.log 2>&1 &
# 读取 /tmp/oob.log 或 oob.jsonl 中的 payload 域名，注入目标（SSRF/盲 XSS/盲 RCE/log4j）
# 等 10-30 秒再查看 oob.jsonl 是否收到 DNS/HTTP/SMTP 回连。
```
OOB 只验证“目标确实发起外连”；结合请求/响应/命令回显才可 `report_finding`。

## 写回与边界
- 每个 /24 的扫描证据必须用 `record_fact` 带上 `covered_blocks: ["a.b.c.0/24"]`；
  只认 fact，不认 intent。
- 小样本先试跑，验证出口与结果后再批量；单次远程命令控制在 10 秒内，
  大任务用后台 + 进度文件，不在 Worker 里长 sleep。
- 目标机上的临时脚本/结果只写在本次意图工作目录；不要写平台 IP、内网地址、平台域名。
