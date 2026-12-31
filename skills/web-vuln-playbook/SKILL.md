---
name: web-vuln-playbook
description: Web 漏洞验证打法手册：按 SQLi/XSS/SSRF/SSTI/文件上传/反序列化/JWT/API/GraphQL/子域接管选择已装工具，给出 PoC 证据门槛与停止条件。
---

# Web Vulnerability Playbook（v1.0.54）

原则：**先确认回显/回连（observed），再 `report_finding`；只有版本猜测不报洞。**
所有外部请求走 `HTTP_PROXY=http://127.0.0.1:8788`，不要 `--noproxy`。

## 1. SQL 注入 → sqlmap
```bash
sqlmap -u "<URL>" --batch --risk 1 --level 2 --proxy=http://127.0.0.1:8788 \
  --output-dir=<工作目录>/sqlmap
```
只做只读验证（boolean/time/报错/联合查询）；不要用 `--dump-all` 或写文件模块；
证据要保留 sqlmap 输出中的注入点与 DBMS 回显。

## 2. XSS → dalfox
```bash
dalfox url "<URL>" --silent --no-spinner
dalfox file urls.txt --silent
```
若 dalfox 不支持代理参数，用 `env HTTP_PROXY=http://127.0.0.1:8788 HTTPS_PROXY=...`；
先确认请求实际经 8788。盲 XSS 搭配 `oob-blind-testing` 的 payload。

## 3. 参数发现 → arjun
```bash
arjun -u "<URL>" -m GET,POST --stable
```
只把确认参与响应差异的参数交给下一步验证；不要拿参数名清单当漏洞。

## 4. 命令注入 / SSTI / XXE / 反序列化
- 平台无专用 commix/tplmap 时，用 `curl` 做最小时间/回显差分并严格计时；
- 先做无害 marker（echo/算术）确认执行，再升格为 `id`/`whoami` 取证；
- 不执行写入、删除、反弹 shell、下载执行等破坏性动作；
- 盲打用 OOB payload（interactsh）确认外连。

## 5. JWT / 认证 / 会话
- 解码 header/payload，测试 `alg:none`、弱 HS256 密钥、`kid` 注入、过期/签名校验绕过；
- OAuth/OIDC：检查 `state`/`redirect_uri`/`scope`/PKCE；  
- 每条结论都要有“原请求 vs 篡改请求”的响应差异证据。

## 6. API / GraphQL
- 先测未授权、IDOR/BOLA（换对象 ID/租户 ID）、批量赋值、方法覆盖；
- GraphQL：introspection、字段/别名/批量查询深度；仅做只读查询，不用资源耗尽型 query。

## 7. 子域接管
- `dnsx`/`tlsx` 找 CNAME → 检查是否指向未声明的 SaaS 端点（GitHub Pages、S3、Heroku、Vercel 等）；
- 必须确认“可注册但未注册”的悬空目标；只凭 CNAME 不算接管；
- 不实际抢占目标，只记录证据与风险说明。

## 8. 证据与停止条件
每个 `report_finding` 至少包含：
1. 漏洞入口：URL/方法/参数/请求原文；
2. 复现步骤：每一步真实请求/响应或命令回显；
3. 影响：能读到什么/能执行什么/权限边界；
4. `reproduction` 字段按工具要求填全（entry_point / prerequisites / steps / expected / proves）。

同一向量连续失败 3 次换方法；同一参数不无限重放；`record_fact` 记录否定结论
（含实际试过什么），让 Planner 不再派重复意图。
