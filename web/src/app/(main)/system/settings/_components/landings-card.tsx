"use client";

// 多落地管理卡片。
//
// 为什么单独一张卡而不是并进「全局代理」输入框：一条落地不只是"一个地址"——
// 它有用途（扫描 / 模型 / 浏览器 / 搜索 / 更新）、优先级、健康状态和真实出口
// IP。把这些塞进一行输入框里，用户看不出"这条到底给谁用、现在是不是在用"。
//
// 与全局代理的关系：global_proxy 退化为"没有任何落地时的回退"。页面在这里
// 明确写出来，避免用户以为两者冲突。

import * as React from "react";

import { LayersIcon, PlusIcon, RefreshCwIcon, Trash2Icon } from "lucide-react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { api } from "@/lib/api";
import type { Landing, LandingPatch, LandingPurpose } from "@/lib/types";

// 空表单的新建默认值：优先级 100、启用、仅 general 用途。
const blankDraft: LandingPatch = {
  name: "",
  proxy_url: "",
  enabled: true,
  priority: 100,
  purposes: ["general"],
  remark: "",
};

export function LandingsCard() {
  const [landings, setLandings] = React.useState<Landing[]>([]);
  const [purposes, setPurposes] = React.useState<LandingPurpose[]>([]);
  const [loading, setLoading] = React.useState(true);
  const [busy, setBusy] = React.useState<string>("");
  // 新建表单（editingId 为空时显示）。
  const [draft, setDraft] = React.useState<LandingPatch>(blankDraft);

  const reload = React.useCallback(async () => {
    try {
      const r = await api.landings();
      // 后端历史版本会在无绑定时返回 null；这里统一归一化成数组，
      // 免得任何一处 .some/.length 把整页打崩。
      setLandings((r.landings ?? []).map((l) => ({ ...l, routes: l.routes ?? [], selected_for: l.selected_for ?? [] })));
      setPurposes(r.purposes ?? []);
    } catch (e) {
      toast.error("加载落地失败：" + (e as Error).message);
    } finally {
      setLoading(false);
    }
  }, []);

  React.useEffect(() => {
    void reload();
  }, [reload]);

  const create = async () => {
    if (!draft.name?.trim() || !draft.proxy_url?.trim()) {
      toast.error("名称和代理地址都要填");
      return;
    }
    setBusy("create");
    try {
      await api.createLanding(draft);
      setDraft(blankDraft);
      await reload();
      toast.success("已新增落地（先点「探测」验证出口，健康后才会被选路使用）");
    } catch (e) {
      toast.error("新增失败：" + (e as Error).message);
    } finally {
      setBusy("");
    }
  };

  const patch = async (l: Landing, body: LandingPatch) => {
    setBusy("patch-" + l.id);
    try {
      await api.updateLanding(l.id, body);
      await reload();
    } catch (e) {
      toast.error("保存失败：" + (e as Error).message);
    } finally {
      setBusy("");
    }
  };

  const remove = async (l: Landing) => {
    if (!window.confirm(`删除落地「${l.name}」？指向它的用途绑定会一并清除。`)) return;
    setBusy("del-" + l.id);
    try {
      await api.deleteLanding(l.id);
      await reload();
      toast.success("已删除");
    } catch (e) {
      toast.error("删除失败：" + (e as Error).message);
    } finally {
      setBusy("");
    }
  };

  const probe = async (l: Landing) => {
    setBusy("probe-" + l.id);
    try {
      const r = await api.probeLanding(l.id);
      await reload();
      if (r.landing?.healthy) {
        toast.success(`出口 IP ${r.landing.exit_ip || "?"}（${r.landing.last_latency_ms}ms）`);
      } else {
        toast.error("探测失败：" + (r.landing?.health_error || "未知原因"));
      }
    } catch (e) {
      toast.error("探测失败：" + (e as Error).message);
    } finally {
      setBusy("");
    }
  };

  const probeAll = async () => {
    setBusy("probe-all");
    try {
      const r = await api.probeAllLandings();
      setLandings((r.landings ?? []).map((l) => ({ ...l, routes: l.routes ?? [], selected_for: l.selected_for ?? [] })));
      toast.success("已全部探测");
    } catch (e) {
      toast.error("探测失败：" + (e as Error).message);
    } finally {
      setBusy("");
    }
  };

  // 用途绑定：把某条落地绑到某个用途（追加到末尾，即最低优先级）。
  const bind = async (purpose: string, l: Landing) => {
    const cur = landingsForPurpose(landings, purpose);
    if (cur.some((x) => x.id === l.id)) return;
    setBusy("bind-" + purpose);
    try {
      await api.saveLandingRoutes(purpose, [...cur.map((x) => x.id), l.id]);
      await reload();
    } catch (e) {
      toast.error("绑定失败：" + (e as Error).message);
    } finally {
      setBusy("");
    }
  };

  // 解除绑定。
  const unbind = async (purpose: string, l: Landing) => {
    const cur = landingsForPurpose(landings, purpose).filter((x) => x.id !== l.id);
    setBusy("bind-" + purpose);
    try {
      await api.saveLandingRoutes(purpose, cur.map((x) => x.id));
      await reload();
    } catch (e) {
      toast.error("解绑失败：" + (e as Error).message);
    } finally {
      setBusy("");
    }
  };

  return (
    <Card className="mb-4 break-inside-avoid md:mb-6">
      <CardHeader>
        <CardTitle className="flex items-center gap-2 text-base">
          <LayersIcon className="size-4" />
          多落地部署
        </CardTitle>
        <CardDescription>
          一条落地 = 一个可独立选用的出站出口。这里配置多个出口，再指定
          <b>每种流量用哪个出口</b>，避免扫描把 IP 打黑时连带把模型调用一起掐死。
          <br />
          选路优先级：<b>该用途绑定的落地</b>（按顺序） → <b>通用出站</b> → <b>上面的全局代理</b>。
          全都没配才回退到全局代理，所以只填全局代理也能照常工作。
          <br />
          新建的落地是<b>未探测</b>状态，<b>只有探测通过且启用的落地才会被选中</b>——
          点「探测」拿回真实出口 IP 后才算可用。
        </CardDescription>
      </CardHeader>
      <CardContent className="flex flex-col gap-4">
        {/* ---- 新建 ---- */}
        <div className="flex flex-col gap-2 rounded-md border p-3">
          <div className="flex flex-wrap items-end gap-2">
            <div className="flex min-w-40 flex-1 flex-col gap-1">
              <Label htmlFor="landing-name" className="text-xs font-normal text-muted-foreground">
                名称
              </Label>
              <Input
                id="landing-name"
                autoComplete="off"
                placeholder="例如 香港入口A"
                value={draft.name ?? ""}
                onChange={(e) => setDraft((d) => ({ ...d, name: e.target.value }))}
              />
            </div>
            <div className="flex min-w-64 flex-[2] flex-col gap-1">
              <Label htmlFor="landing-url" className="text-xs font-normal text-muted-foreground">
                代理地址
              </Label>
              <Input
                id="landing-url"
                autoComplete="off"
                placeholder="socks5://user:pass@host:port 或 http://host:port"
                value={draft.proxy_url ?? ""}
                onChange={(e) => setDraft((d) => ({ ...d, proxy_url: e.target.value }))}
              />
            </div>
            <div className="flex w-24 flex-col gap-1">
              <Label htmlFor="landing-prio" className="text-xs font-normal text-muted-foreground">
                优先级
              </Label>
              <Input
                id="landing-prio"
                type="number"
                value={draft.priority ?? 100}
                onChange={(e) => setDraft((d) => ({ ...d, priority: Number(e.target.value) }))}
              />
            </div>
            <Button type="button" onClick={create} disabled={busy === "create"}>
              <PlusIcon className="size-4" />
              新增
            </Button>
          </div>
          <div className="flex flex-wrap items-center gap-2">
            <span className="text-muted-foreground text-xs">允许用途：</span>
            {purposes.map((p) => {
              const on = (draft.purposes ?? []).includes(p.key);
              return (
                <Button
                  key={p.key}
                  type="button"
                  size="sm"
                  variant={on ? "default" : "outline"}
                  onClick={() =>
                    setDraft((d) => {
                      const cur = d.purposes ?? [];
                      const next = on ? cur.filter((x) => x !== p.key) : [...cur, p.key];
                      return { ...d, purposes: next.length ? next : ["general"] };
                    })
                  }
                >
                  {p.label}
                </Button>
              );
            })}
          </div>
        </div>

        {/* ---- 列表 ---- */}
        <div className="flex items-center justify-between">
          <span className="text-muted-foreground text-xs">
            {loading ? "加载中…" : `共 ${landings.length} 条落地`}
          </span>
          <Button type="button" size="sm" variant="outline" onClick={probeAll} disabled={busy === "probe-all"}>
            <RefreshCwIcon className="size-4" />
            {busy === "probe-all" ? "探测中…" : "全部探测"}
          </Button>
        </div>

        {!loading && landings.length === 0 && (
          <p className="text-muted-foreground text-xs">还没有落地。上面填一条并「探测」通过后即可使用。</p>
        )}

        {landings.map((l) => (
          <div key={l.id} className="flex flex-col gap-2 rounded-md border p-3">
            <div className="flex flex-wrap items-center gap-2">
              <span className="font-medium">{l.name}</span>
              <span
                className={
                  l.healthy ? "text-emerald-600 text-xs" : l.last_probe_at ? "text-destructive text-xs" : "text-muted-foreground text-xs"
                }
                title={l.health_error || "尚未探测"}
              >
                {l.healthy ? `✓ 出口 ${l.exit_ip || "?"} · ${l.last_latency_ms}ms` : l.last_probe_at ? "✗ 探测失败" : "· 未探测"}
              </span>
              <span className="text-muted-foreground text-xs">优先级 {l.priority}</span>
              {(l.selected_for ?? []).length > 0 && (
                <span className="text-xs text-amber-700" title="当前这些用途实际会用它出网">
                  正在生效：{(l.selected_for ?? []).map((k) => purposeLabel(purposes, k)).join("、")}
                </span>
              )}
              <div className="ml-auto flex items-center gap-2">
                <Switch
                  checked={l.enabled}
                  disabled={busy === "patch-" + l.id}
                  onCheckedChange={(v) => void patch(l, { enabled: v })}
                  title="停用后任何用途都不会选中它"
                />
                <Button type="button" size="sm" variant="outline" onClick={() => void probe(l)} disabled={busy === "probe-" + l.id}>
                  {busy === "probe-" + l.id ? "探测中…" : "探测"}
                </Button>
                <Button type="button" size="sm" variant="ghost" onClick={() => void remove(l)} disabled={busy === "del-" + l.id}>
                  <Trash2Icon className="size-4" />
                </Button>
              </div>
            </div>

            <code className="text-muted-foreground break-all text-xs">{l.proxy_url}</code>

            {/* 用途绑定：每个用途一行，点选/取消即改绑定顺序（追加到末尾）。 */}
            <div className="flex flex-wrap items-center gap-2">
              <span className="text-muted-foreground text-xs">绑定用途：</span>
              {purposes.map((p) => {
                const bound = (l.routes ?? []).some((r) => r.purpose === p.key);
                return (
                  <Button
                    key={p.key}
                    type="button"
                    size="sm"
                    variant={bound ? "default" : "outline"}
                    disabled={busy === "bind-" + p.key}
                    onClick={() => (bound ? void unbind(p.key, l) : void bind(p.key, l))}
                  >
                    {p.label}
                  </Button>
                );
              })}
            </div>
          </div>
        ))}
      </CardContent>
    </Card>
  );
}

// landingsForPurpose 取某个用途当前的绑定（按 priority 顺序）。
function landingsForPurpose(all: Landing[], purpose: string): Landing[] {
  return all
    .filter((l) => (l.routes ?? []).some((r) => r.purpose === purpose))
    .sort((a, b) => {
      const pa = (a.routes ?? []).find((r) => r.purpose === purpose)?.priority ?? 9999;
      const pb = (b.routes ?? []).find((r) => r.purpose === purpose)?.priority ?? 9999;
      return pa - pb || a.id - b.id;
    });
}

// purposeLabel 把用途 key 翻成中文；未知 key 原样显示。
function purposeLabel(purposes: LandingPurpose[], key: string): string {
  return purposes.find((p) => p.key === key)?.label ?? key;
}