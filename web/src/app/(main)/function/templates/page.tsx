"use client";

// 任务模板管理页。
//
// 模板的增删改后端一直都有（/api/task-templates 的完整 CRUD），但界面上只能在
// 创建任务时挑一个用、改不了也删不掉。内置模板的文案会随版本升级，运营者更需要
// 一个能看全貌、能就地改、能删掉不需要的地方——这个页面就是补这个入口。

import * as React from "react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { api } from "@/lib/api";
import type { TaskTemplate } from "@/lib/types";
import { cn } from "@/lib/utils";

type Draft = {
  id: number | null; // null = 新建
  name: string;
  description: string;
  goal: string;
  remark: string;
  worker_count: number;
};

const emptyDraft: Draft = { id: null, name: "", description: "", goal: "", remark: "", worker_count: 0 };

function toDraft(t: TaskTemplate): Draft {
  return {
    id: t.id,
    name: t.name,
    description: t.description ?? "",
    goal: t.goal ?? "",
    remark: t.remark ?? "",
    worker_count: t.worker_count ?? 0,
  };
}

function fmtTime(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "-";
  const p = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}`;
}

export default function TaskTemplatesPage() {
  const [items, setItems] = React.useState<TaskTemplate[]>([]);
  const [draft, setDraft] = React.useState<Draft | null>(null);
  const [busy, setBusy] = React.useState(false);
  const [err, setErr] = React.useState("");
  const [note, setNote] = React.useState("");

  const load = React.useCallback(async () => {
    setErr("");
    try {
      setItems(await api.taskTemplates());
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    }
  }, []);

  React.useEffect(() => {
    void load();
  }, [load]);

  async function save() {
    if (!draft) return;
    if (!draft.name.trim()) {
      setErr("模板名不能为空");
      return;
    }
    setBusy(true);
    setErr("");
    setNote("");
    try {
      const payload = {
        name: draft.name.trim(),
        description: draft.description,
        goal: draft.goal,
        remark: draft.remark,
        worker_count: Number(draft.worker_count) || 0,
      };
      if (draft.id == null) {
        await api.createTaskTemplate(payload);
        setNote("已创建");
      } else {
        await api.updateTaskTemplate(draft.id, payload);
        setNote("已保存");
      }
      setDraft(null);
      await load();
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  }

  async function remove(t: TaskTemplate) {
    if (!window.confirm(`删除模板「${t.name}」？此操作不可撤销。`)) return;
    setBusy(true);
    setErr("");
    setNote("");
    try {
      await api.deleteTaskTemplate(t.id);
      if (draft?.id === t.id) setDraft(null);
      setNote("已删除");
      await load();
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="flex h-full min-h-0 flex-col gap-4 p-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="text-lg font-semibold">任务模板</h1>
          <p className="text-muted-foreground mt-1 text-xs">
            内置模板会随版本升级同步文案；一旦你在这里改动过，升级就不再覆盖它（保留你的版本）。
          </p>
        </div>
        <div className="flex gap-2">
          <Button size="sm" variant="outline" onClick={() => void load()} disabled={busy}>
            刷新
          </Button>
          <Button size="sm" onClick={() => setDraft({ ...emptyDraft })} disabled={busy}>
            新建模板
          </Button>
        </div>
      </div>

      {err ? (
        <div className="rounded-md border border-red-300 bg-red-50 px-3 py-2 text-sm text-red-700 dark:border-red-900 dark:bg-red-950 dark:text-red-300">
          {err}
        </div>
      ) : null}
      {note ? (
        <div className="rounded-md border border-emerald-300 bg-emerald-50 px-3 py-2 text-sm text-emerald-700 dark:border-emerald-900 dark:bg-emerald-950 dark:text-emerald-300">
          {note}
        </div>
      ) : null}

      <div className="flex min-h-0 flex-1 gap-4">
        {/* 左侧列表 */}
        <div className="min-h-0 w-72 shrink-0 overflow-auto rounded-md border">
          {items.length === 0 ? (
            <div className="text-muted-foreground p-4 text-sm">还没有模板</div>
          ) : (
            <ul>
              {items.map((t) => (
                <li key={t.id} className="border-b last:border-b-0">
                  <button
                    type="button"
                    onClick={() => setDraft(toDraft(t))}
                    className={cn(
                      "w-full px-3 py-2 text-left text-sm hover:bg-muted/60",
                      draft?.id === t.id && "bg-muted",
                    )}
                  >
                    <div className="truncate font-medium">{t.name}</div>
                    <div className="text-muted-foreground mt-0.5 text-xs">
                      {t.worker_count ? `${t.worker_count} worker · ` : ""}
                      更新于 {fmtTime(t.updated_at)}
                    </div>
                  </button>
                </li>
              ))}
            </ul>
          )}
        </div>

        {/* 右侧编辑区 */}
        <div className="min-h-0 flex-1 overflow-auto rounded-md border p-3">
          {!draft ? (
            <div className="text-muted-foreground flex h-full items-center justify-center text-sm">
              从左侧选一个模板，或点「新建模板」
            </div>
          ) : (
            <div className="flex h-full flex-col gap-3">
              <div className="grid grid-cols-[1fr_140px] gap-3">
                <label className="flex flex-col gap-1 text-xs">
                  <span className="text-muted-foreground">模板名</span>
                  <Input
                    value={draft.name}
                    onChange={(e) => setDraft({ ...draft, name: e.target.value })}
                    placeholder="例如：落地节点全链（全新版本）"
                  />
                </label>
                <label className="flex flex-col gap-1 text-xs">
                  <span className="text-muted-foreground">Worker 数（0=用全局）</span>
                  <Input
                    type="number"
                    min={0}
                    value={draft.worker_count}
                    onChange={(e) => setDraft({ ...draft, worker_count: Number(e.target.value) })}
                  />
                </label>
              </div>

              <label className="flex flex-col gap-1 text-xs">
                <span className="text-muted-foreground">预设备注（可选）</span>
                <Input
                  value={draft.remark}
                  onChange={(e) => setDraft({ ...draft, remark: e.target.value })}
                  placeholder="创建任务时会带进备注"
                />
              </label>

              <label className="flex min-h-0 flex-1 flex-col gap-1 text-xs">
                <span className="text-muted-foreground">Description（任务描述模板，含填写区）</span>
                <textarea
                  value={draft.description}
                  onChange={(e) => setDraft({ ...draft, description: e.target.value })}
                  spellCheck={false}
                  className="min-h-40 flex-1 resize-y rounded-md border bg-transparent p-2 font-mono text-xs leading-relaxed outline-none focus:ring-1 focus:ring-ring"
                />
              </label>

              <label className="flex min-h-0 flex-1 flex-col gap-1 text-xs">
                <span className="text-muted-foreground">Goal（达成判定）</span>
                <textarea
                  value={draft.goal}
                  onChange={(e) => setDraft({ ...draft, goal: e.target.value })}
                  spellCheck={false}
                  className="min-h-32 flex-1 resize-y rounded-md border bg-transparent p-2 font-mono text-xs leading-relaxed outline-none focus:ring-1 focus:ring-ring"
                />
              </label>

              <div className="flex items-center justify-end gap-2">
                <Button size="sm" variant="ghost" onClick={() => setDraft(null)} disabled={busy}>
                  取消
                </Button>
                {draft.id != null ? (
                  <Button
                    size="sm"
                    variant="outline"
                    onClick={() => {
                      const t = items.find((x) => x.id === draft.id);
                      if (t) void remove(t);
                    }}
                    disabled={busy}
                  >
                    删除
                  </Button>
                ) : null}
                <Button size="sm" onClick={() => void save()} disabled={busy}>
                  {busy ? "保存中…" : draft.id == null ? "创建" : "保存"}
                </Button>
              </div>
            </div>
          )}
        </div>
      </div>
    </div>
  );
}
