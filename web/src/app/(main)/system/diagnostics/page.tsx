"use client";

// 系统自检页。后端 GET /api/diagnostics 把"数据库 / 播种 / LLM / 出口策略 /
// 运行时"聚合成一份只读报告，这里只负责渲染与刷新；不做任何本地推断，
// 免得页面结论和实际配置对不上。

import * as React from "react";
import { Button } from "@/components/ui/button";
import { api } from "@/lib/api";
import type { DiagCheck, DiagnosticsResponse } from "@/lib/types";
import { cn } from "@/lib/utils";

const tone: Record<DiagCheck["status"], { dot: string; text: string; label: string }> = {
  ok: { dot: "bg-emerald-500", text: "text-emerald-600 dark:text-emerald-400", label: "正常" },
  warn: { dot: "bg-amber-500", text: "text-amber-600 dark:text-amber-400", label: "注意" },
  fail: { dot: "bg-red-500", text: "text-red-600 dark:text-red-400", label: "异常" },
};

function fmtDuration(sec: number): string {
  if (!Number.isFinite(sec) || sec < 0) return "-";
  const d = Math.floor(sec / 86400);
  const h = Math.floor((sec % 86400) / 3600);
  const m = Math.floor((sec % 3600) / 60);
  if (d > 0) return `${d} 天 ${h} 小时`;
  if (h > 0) return `${h} 小时 ${m} 分`;
  if (m > 0) return `${m} 分`;
  return `${Math.floor(sec)} 秒`;
}

function fmtTime(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "-";
  const p = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
}

const countLabels: Record<string, string> = {
  tables: "数据表",
  tasks: "任务",
  findings: "漏洞",
  agents: "Agent",
  task_templates: "模板",
  llm_profiles: "LLM 配置",
  landings: "落地",
};

export default function DiagnosticsPage() {
  const [data, setData] = React.useState<DiagnosticsResponse | null>(null);
  const [loading, setLoading] = React.useState(false);
  const [err, setErr] = React.useState("");

  const load = React.useCallback(async () => {
    setLoading(true);
    setErr("");
    try {
      setData(await api.diagnostics());
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setLoading(false);
    }
  }, []);

  React.useEffect(() => {
    void load();
  }, [load]);

  const overall = data?.overall ?? "ok";
  const report = data?.report;
  const counts = report?.counts ?? {};
  const countKeys = Object.keys(countLabels).filter((k) => k in counts);

  return (
    <div className="flex h-full flex-col gap-4 p-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="text-lg font-semibold">系统自检</h1>
          <p className="text-muted-foreground mt-1 text-xs">
            只读体检，不会改动任何配置。模型连通性、代理连通性请在对应页面单独测试（那些会真的发包）。
          </p>
        </div>
        <Button size="sm" variant="outline" onClick={() => void load()} disabled={loading}>
          {loading ? "检查中…" : "重新检查"}
        </Button>
      </div>

      {err ? (
        <div className="rounded-md border border-red-300 bg-red-50 px-3 py-2 text-sm text-red-700 dark:border-red-900 dark:bg-red-950 dark:text-red-300">
          体检请求失败：{err}
        </div>
      ) : null}

      {report ? (
        <div
          className={cn(
            "rounded-md border px-3 py-2 text-sm",
            overall === "fail"
              ? "border-red-300 bg-red-50 text-red-700 dark:border-red-900 dark:bg-red-950 dark:text-red-300"
              : overall === "warn"
                ? "border-amber-300 bg-amber-50 text-amber-800 dark:border-amber-900 dark:bg-amber-950 dark:text-amber-300"
                : "border-emerald-300 bg-emerald-50 text-emerald-700 dark:border-emerald-900 dark:bg-emerald-950 dark:text-emerald-300",
          )}
        >
          {overall === "fail"
            ? "存在异常项：任务很可能跑不起来，按下面失败的项逐条修。"
            : overall === "warn"
              ? "基本可用，但有需要留意的项（多为尚未配置的功能）。"
              : "全部检查通过。"}
        </div>
      ) : null}

      {report ? (
        <div className="text-muted-foreground flex flex-wrap gap-x-6 gap-y-1 text-xs">
          <span>版本 {report.version}</span>
          <span>构建 {report.go_version}</span>
          <span>平台 {report.os}</span>
          <span>已运行 {fmtDuration(report.uptime_sec)}</span>
          <span>启动于 {fmtTime(report.started_at)}</span>
        </div>
      ) : null}

      <div className="min-h-0 flex-1 overflow-auto rounded-md border">
        <table className="w-full border-collapse text-sm">
          <thead className="bg-muted/50 sticky top-0 backdrop-blur">
            <tr className="text-left">
              <th className="w-40 px-3 py-2 font-medium">检查项</th>
              <th className="w-20 px-3 py-2 font-medium">结果</th>
              <th className="px-3 py-2 font-medium">说明</th>
            </tr>
          </thead>
          <tbody>
            {(report?.checks ?? []).map((c) => {
              const t = tone[c.status] ?? tone.ok;
              return (
                <tr key={c.key} className="border-t align-top">
                  <td className="px-3 py-2 font-medium">{c.title}</td>
                  <td className="px-3 py-2">
                    <span className="inline-flex items-center gap-1.5">
                      <span className={cn("h-2 w-2 rounded-full", t.dot)} />
                      <span className={t.text}>{t.label}</span>
                    </span>
                  </td>
                  <td className="px-3 py-2">
                    <div>{c.detail}</div>
                    {c.hint ? <div className="text-muted-foreground mt-0.5 text-xs">建议：{c.hint}</div> : null}
                  </td>
                </tr>
              );
            })}
            {report && report.checks.length === 0 ? (
              <tr>
                <td colSpan={3} className="text-muted-foreground px-3 py-6 text-center">
                  没有检查结果
                </td>
              </tr>
            ) : null}
          </tbody>
        </table>
      </div>

      {countKeys.length > 0 ? (
        <div className="flex flex-wrap gap-2">
          {countKeys.map((k) => (
            <div key={k} className="rounded-md border px-3 py-1.5 text-xs">
              <span className="text-muted-foreground">{countLabels[k]}</span>
              <span className="ml-2 font-medium tabular-nums">{counts[k]}</span>
            </div>
          ))}
        </div>
      ) : null}
    </div>
  );
}
