---
name: api-graphql-testing
description: API 与 GraphQL 测试流程：OpenAPI/Swagger 解析、GraphQL introspection、IDOR/BOLA、批量赋值、方法覆盖与 JWT 检查（配合 arjun/curl/nuclei）。
---

# API / GraphQL Testing（v1.0.54）

## 入口发现
- 获取 `/openapi.json`、`/swagger.json`、`/api-docs`、`/v2/api-docs`、GraphQL endpoint；
- 用 `gau`/`katana`/`ffuf` 结果补齐接口列表；参数用 `arjun` 发现；
- 先在 `add_task_scope` 登记新子域/接口归属，再发包。

## GraphQL
- Introspection：
  ```bash
  curl -sS --max-time 10 -H 'Content-Type: application/json' \
    -d '{"query":"{__schema{types{name fields{name}}}"}' "<endpoint>/graphql"
  ```
- 关闭 introspection 时用字段建议/报错差分，少量只读查询，不做深度/递归资源耗尽攻击；
- 测试对象级授权：不同 token/租户下同一 node id 的可见性差异（IDOR/BOLA）；
- 证据保留 query、变量、HTTP 响应与状态码。

## REST / OpenAPI
- 从 OpenAPI 生成请求清单后逐条验证：未授权访问、越权（换 id/租户）、批量赋值
  （额外字段如 is_admin/role）、HTTP 方法覆盖（X-HTTP-Method-Override）、
  错误泄露、速率限制；
- 使用 `arjun` 做参数发现，只把造成响应差异的参数纳入下一步；
- 敏感操作（DELETE/PUT/写）只在授权范围内且非破坏性前提下测试，必要时只做权限拒绝验证。

## JWT / 认证
- 检查 `alg`、签名验证、`exp`/`nbf`、`aud`/`iss`；测试 none/弱密钥/密钥混淆；
- OAuth2/OIDC 检查 `state`、`redirect_uri`、PKCE、scope；
- 每个结论保留原始 token 声明（脱敏签名）与对比响应。

## 写回
- 确认可利用漏洞 → `report_finding`，evidence 包含原始 HTTP 请求/响应摘要与复现步骤；
- 认证/授权边界观察→ `record_fact`；重复测试同一接口不超 3 次。
