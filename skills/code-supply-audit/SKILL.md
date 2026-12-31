---
name: code-supply-audit
description: 源码/依赖/凭据/镜像审计：gitleaks、trufflehog、osv-scanner、trivy 的使用与证据落库；本地/离线优先。
---

# 源码与供应链审计（v1.0.54 预装）

适用：获取源码、仓库归档、备份、容器镜像、SBOM 后做静态核查。
这些都是本地分析工具；首次拉规则/漏洞库可能需要通过代理访问官方源或 GitHub，
默认使用容器内 `HTTP_PROXY/HTTPS_PROXY`（8788）。

## gitleaks（Git 仓库中的 secret）
```bash
gitleaks detect --source <源码目录> --no-git --report-format json \
  --report-path <工作目录>/gitleaks.json
```
（有 `.git` 时去掉 `--no-git`；不要用 `--no-verify` 之类跳过校验。）
报告中的 `RuleID`、`File`、`Match` 是证据；密钥值只写入受控 finding，不贴到公开报告。

## trufflehog（文件系统/仓库扫描 secret，活动验证）
```bash
trufflehog filesystem <目录> --json > <工作目录>/trufflehog.jsonl
trufflehog git file://<仓库目录> --json > <工作目录>/trufflehog.jsonl
```
对返回的 verified/unverified 分类如实记录；不主动用发现的密钥登录任何第三方。

## osv-scanner（依赖漏洞）
```bash
osv-scanner --lockfile <lockfile> --format json > <工作目录>/osv.json
osv-scanner --sbom <sbom.json> --format json
```
点出 CVE/OSV ID、受影响包版本、修复版本；依赖版本命中不等于可利用，需要结合运行环境验证。

## trivy（镜像、文件系统、配置、secret）
```bash
trivy fs --scanners vuln,secret,misconfig <目录> --format json -o <工作目录>/trivy.json
trivy image <image:tag> --format json -o <工作目录>/trivy-image.json
```
镜像扫描需本地有 Docker/OCI 归档（`trivy image --input <tar>`）；无镜像源时只做 fs。

## 写回要求
- 已证实的高危：`report_finding`（包含文件路径/行号/命令/输出摘要与影响）；
- 依赖/配置风险：`record_fact` 或 finding，标明是静态证据、未做动态验证；
- 记录工具版本与命令，方便复现；不要修改或删除目标源码/文件。
