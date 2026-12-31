---
name: oob-blind-testing
description: 带外（OOB）测试流程：用 interactsh-client 生成 payload，验证盲 SSRF、盲 XSS、盲命令注入、Log4j/JNDI 等无回显漏洞，并如实落库证据。
---

# OOB / Blind Testing（interactsh-client）

## 适用场景
- 盲 SSRF（目标不回显响应、只访问了我们给的 URL）
- 盲 XSS（弹窗/回调触发验证）
- 盲命令注入 / 模板注入（sleep 不可靠时用 DNS/HTTP 回连）
- Log4j/JNDI 类外连、XXE 外部实体、SSTI 盲测

## 流程

1. **起一个会话**（放后台，避免阻塞 Worker 轮询）：
   ```bash
   mkdir -p /app/data/tasks/<task>/i<id>
   timeout 240 interactsh-client -json -o /app/data/tasks/<task>/i<id>/oob.jsonl \
       >/app/data/tasks/<task>/i<id>/oob.log 2>&1 &
   ```
2. **取 payload 域名**：
   ```bash
   grep -oE '[a-z0-9]+\.[a-z0-9.-]+\.(oast\.pro|oast\.live|oast\.site|oast\.online|oast\.fun|oast\.me)' \
     /app/data/tasks/<task>/i<id>/oob.log | head -1
   ```
   记下唯一 payload（每次注入换子域/路径，便于对应到具体参数）。
3. **注入并记录**：在请求参数、Host、Referer、X-Forwarded-For、XML、Log4j 字段等位置注入
   payload；保存完整请求原文与时间到工作目录。
4. **等待并查看结果**：每次用 ≤30 秒的 `sleep`/短循环等待（Worker 工具层拦截 >30 秒 sleep），
   然后 `tail`/`grep` `oob.jsonl`：
   - 收到 `DNS / HTTP / SMTP / LDAP` interaction 才说明目标发起了外连；
   - 检查来源 IP 是否为目标资产 IP（可能经过目标自己的出口/CDN，不能仅凭空结果当证据）。
5. **写回**：
   - 确认可利用：`report_finding`，evidence 写 payload、注入点、回连记录原文；
   - 只收到一次无归属回连 / 无法确认对应关系：`record_fact`，confidence=inferred；
   - 没有回连：如实记一条否定 conclusion，并注明已等待时长与 payload。

## 注意事项
- 优先用平台预装 `interactsh-client`（ProjectDiscovery）；默认 oast 域若被目标/出口策略屏蔽，
  改填自建 interactsh server（`interactsh-client -server <host>`）。
- 回连流量经平台出口代理时不会暴露平台 IP；**绝不要在 payload/注释里写入平台 IP**。
- 回连 payload 只作为验证证据，不要用它做破坏性动作；每条回连都与一次注入请求一一对应。
- 不超过 3 次重复注入同一位置；无回连就换参数/位置，而不是无限重试。
