"use client";

import * as React from "react";

import { CpuIcon, FlaskConicalIcon, KeyboardIcon, RadioTowerIcon, SearchIcon, ShieldAlertIcon } from "lucide-react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Field, FieldContent, FieldDescription, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { api } from "@/lib/api";
import { createLatestRequest } from "@/lib/latest-request";
import { CHAT_SEND_MODE_OPTIONS, type ChatSendMode, setChatSendMode, useChatSendMode } from "@/lib/chat-send-mode";
import type {
  EgressReport,
  LLMProfile,
  ProxyNode,
  Settings,
  WebSearchDDGSStatus,
  WebSearchKeyInfo,
  WorkerPool,
} from "@/lib/types";

import { useEgressIp } from "../../_components/egress-ip-banner";
import { BasicAuthCard } from "./_components/basic-auth-card";
import { LandingsCard } from "./_components/landings-card";
import { UpdateCard } from "./_components/update-card";

type EgressMode = "force_proxy" | "proxy_fallback" | "direct";

// maskProxy 只显示到账号和 ***，避免把代理密码直接摊在设置页上。
function maskProxy(raw: string): string {
  return raw.replace(/(:\/\/[^:@/]*:)[^@]*@/, "$1***@");
}

function egressModeStatus(mode: EgressMode, hasProxy: boolean) {
  if (mode === "direct") return "当前为强制直连 · 不使用全局代理";
  if (!hasProxy) return "未配置全局代理 · 目标流量直连出网";
  if (mode === "force_proxy") return "当前为强制代理 · 代理不可用时请求阻断";
  return "当前为代理优先 · 代理失败时回退直连";
}

export default function SystemSettingsPage() {
  const [credentialAgent, setCredentialAgent] = React.useState(false);
  const [credentialBinding, setCredentialBinding] = React.useState(false);
  const [savingCredentials, setSavingCredentials] = React.useState(false);
  const [intelligenceEnabled, setIntelligenceEnabled] = React.useState(false);
  const [taskAutoTitleEnabled, setTaskAutoTitleEnabled] = React.useState(false);
  const [chatAutoTitleEnabled, setChatAutoTitleEnabled] = React.useState(false);
  const [savingIntelligence, setSavingIntelligence] = React.useState(false);
  const [trafficCapture, setTrafficCapture] = React.useState(false);
  const [agentTrafficBinding, setAgentTrafficBinding] = React.useState(false);
  // 流量保留策略（长期运行必须有上限；单位在 UI 用 MB，接口用字节）
  const [trafficDays, setTrafficDays] = React.useState("3");
  const [trafficMaxMB, setTrafficMaxMB] = React.useState("3072");
  const [trafficHeadOnly, setTrafficHeadOnly] = React.useState("");
  const [trafficSkip, setTrafficSkip] = React.useState("");
  const [savingTrafficPolicy, setSavingTrafficPolicy] = React.useState(false);
  const [webSearch, setWebSearch] = React.useState(false);
  const [tavilyKeys, setTavilyKeys] = React.useState<WebSearchKeyInfo[]>([]);
  const [exaKeys, setExaKeys] = React.useState<WebSearchKeyInfo[]>([]);
  const [ddgsStatus, setDdgsStatus] = React.useState<WebSearchDDGSStatus | null>(null);
  const [tavilyKeyInput, setTavilyKeyInput] = React.useState("");
  const [exaKeyInput, setExaKeyInput] = React.useState("");
  const [savingKey, setSavingKey] = React.useState(false);
  const [proxyInput, setProxyInput] = React.useState("");
  const [globalProxyInput, setGlobalProxyInput] = React.useState("");
  const [egressMode, setEgressMode] = React.useState<EgressMode>("proxy_fallback");
  const [savingGlobalProxy, setSavingGlobalProxy] = React.useState(false);
  const [savingEgressVisibility, setSavingEgressVisibility] = React.useState(false);
  // 出口探测：测一次真实请求，拿到"直连 / 经全局代理"两条出口 IP。
  const [egressTesting, setEgressTesting] = React.useState(false);
  const [egressReport, setEgressReport] = React.useState<EgressReport | null>(null);
  // 请求序号：改了输入/保存/切捕获之后，在途请求回来时序号已经变了，直接丢弃。
  // 不这么做会出现"结果刚被清空，又被上一次的响应填回来"。
  const egressSeq = React.useRef(createLatestRequest(setEgressTesting));
  // 清空结果并作废在途请求。
  const clearEgressReport = () => {
    egressSeq.current.invalidate();
    setEgressReport(null);
  };
  // 探测地址：留空用公网回显；隔离网填内网回显服务。
  const [egressProbeUrl, setEgressProbeUrl] = React.useState("");
  const [testing, setTesting] = React.useState(false);
  const [loaded, setLoaded] = React.useState(false);
  const [settingsLoaded, setSettingsLoaded] = React.useState(false);
  // 全局代理池的实时健康状态（来自 settings.proxy_nodes，保存后立刻刷新）。
  const [proxyNodes, setProxyNodes] = React.useState<ProxyNode[]>([]);
  // 全局代理节点列表（顺序即优先级）：从 settings.global_proxy 解析，UI 里增删/上下移后整体保存。
  const [proxyList, setProxyList] = React.useState<string[]>([]);
  const [newProxy, setNewProxy] = React.useState("");
  // 平台 IP 展示值（宿主机公网入口）：强制代理下直连被网络层阻断，顶栏靠它显示平台 IP。
  const [platformIpInput, setPlatformIpInput] = React.useState("");
  const [nodeTest, setNodeTest] = React.useState<Record<string, { testing: boolean; ok?: boolean; exit?: string; err?: string }>>({});
  const [saving, setSaving] = React.useState(false);
  const [pyInterp, setPyInterp] = React.useState("");
  const [workers, setWorkers] = React.useState("3");
  const [savingWorkers, setSavingWorkers] = React.useState(false);
  const [workerPools, setWorkerPools] = React.useState<WorkerPool[]>([]);
  const [llmProfiles, setLlmProfiles] = React.useState<LLMProfile[]>([]);
  // 操作约束注入范围(默认都开)。
  const [injectPlanner, setInjectPlanner] = React.useState(true);
  const [injectWorker, setInjectWorker] = React.useState(true);
  // 实验功能:noa 上下文压缩(默认关)。
  const [noaCompaction, setNoaCompaction] = React.useState(false);
  // 纯前端偏好：不走 /api/settings，直接读写 localStorage。
  const sendMode = useChatSendMode();
  const {
    enabled: showEgressIp,
    isLoading: egressProbeLoading,
    setEnabled: setShowEgressIp,
    probeEgress,
  } = useEgressIp();

  const apply = React.useCallback((s: Settings) => {
    setCredentialAgent(!!s.credential_agent_enabled);
    setCredentialBinding(!!s.credential_traffic_binding);
    setIntelligenceEnabled(!!s.task_intelligence_enabled);
    setTaskAutoTitleEnabled(!!s.task_auto_title_enabled);
    setChatAutoTitleEnabled(!!s.chat_auto_title_enabled);
    setTrafficCapture(!!s.traffic_capture);
    setProxyNodes(s.proxy_nodes ?? []);
    setPlatformIpInput(s.platform_ip ?? "");
    setProxyList(
      (s.global_proxy ?? "")
        .split(/[\n,;]+/)
        .map((x) => x.trim())
        .filter(Boolean),
    );
    setAgentTrafficBinding(!!s.agent_traffic_binding);
    setTrafficDays(String(s.traffic_retention_days ?? 3));
    setTrafficMaxMB(String(Math.round((s.traffic_max_bytes ?? 0) / 1048576)));
    setTrafficHeadOnly(s.traffic_head_only_hosts ?? "");
    setTrafficSkip(s.traffic_skip_hosts ?? "");
    setWebSearch(!!s.web_search_enabled);
    setTavilyKeys(s.web_search_tavily_keys ?? []);
    setExaKeys(s.web_search_exa_keys ?? []);
    setDdgsStatus(s.web_search_ddgs ?? null);
    setProxyInput(s.web_search_proxy ?? "");
    const savedProxy = s.global_proxy ?? "";
    setGlobalProxyInput(savedProxy);
    setEgressMode(s.egress_mode ?? "proxy_fallback");
    setPyInterp(s.python_interpreter ?? "");
    setWorkers(String(s.workers ?? 3));
    setWorkerPools(s.worker_pools ?? []);
    setInjectPlanner(s.constraints_inject_planner !== false);
    setInjectWorker(s.constraints_inject_worker !== false);
    setNoaCompaction(!!s.noa_compaction);
  }, []);

  const saveWorkers = () => {
    if (!settingsLoaded) {
      toast.error("设置加载失败，请刷新后再保存 Worker 配置");
      return;
    }
    const n = Number(workers);
    if (workerPools.length > 0) {
      const total = workerPools.reduce((sum, pool) => sum + Number(pool.workers), 0);
      if (workerPools.some((pool) => !pool.profile_id)) {
        toast.error("请选择每个模型池的 LLM 配置");
        return;
      }
      if (workerPools.some((pool) => !Number.isInteger(Number(pool.workers)) || Number(pool.workers) <= 0)) {
        toast.error("每个模型池的 Worker 数必须是大于 0 的整数");
        return;
      }
      if (total > 50) {
        toast.error("Worker 总数不能超过 50");
        return;
      }
      const ids = workerPools.map((pool) => pool.profile_id);
      if (new Set(ids).size !== ids.length) {
        toast.error("不能重复选择同一个 LLM 配置");
        return;
      }
      setSavingWorkers(true);
      api
        .setSettings({
          workers: total,
          worker_pools: workerPools.map((pool) => ({ ...pool, workers: Number(pool.workers) })),
        })
        .then((s) => {
          apply(s);
          toast.success("已保存多模型 Worker 池（对之后启动的任务生效）");
        })
        .catch((e) => toast.error(`保存失败：${(e as Error).message}`))
        .finally(() => setSavingWorkers(false));
      return;
    }
    if (!Number.isInteger(n) || n <= 0) {
      toast.error("并发数必须是大于 0 的整数");
      return;
    }
    setSavingWorkers(true);
    api
      .setSettings({ workers: n, worker_pools: [] })
      .then((s) => {
        apply(s);
        toast.success("已保存并发工作 agent 数（对之后启动的任务生效）");
      })
      .catch((e) => toast.error("保存失败：" + (e as Error).message))
      .finally(() => setSavingWorkers(false));
  };

  const addWorkerPool = () => setWorkerPools((pools) => [...pools, { profile_id: "", workers: 1 }]);

  const savePython = () => {
    setSaving(true);
    api
      .setSettings({ python_interpreter: pyInterp.trim() })
      .then((s) => {
        apply(s);
        toast.success("已保存 Python 解释器配置");
      })
      .catch((e) => toast.error("保存失败：" + (e as Error).message))
      .finally(() => setSaving(false));
  };
  const detectPython = () => {
    setSaving(true);
    api
      .detectPython()
      .then((r) => setPyInterp(r.python_interpreter))
      .catch(() => undefined)
      .finally(() => setSaving(false));
  };

  React.useEffect(() => {
    api
      .settings()
      .then((s) => {
        apply(s);
        setSettingsLoaded(true);
      })
      .catch(() => {
        setSettingsLoaded(false);
        toast.error("设置加载失败，Worker 配置已锁定，避免覆盖服务器上的模型池");
      })
      .finally(() => setLoaded(true));
  }, [apply]);

  React.useEffect(() => {
    api
      .llmProfiles()
      .then(setLlmProfiles)
      .catch(() => setLlmProfiles([]));
  }, []);

  const toggleTraffic = (v: boolean) => {
    setTrafficCapture(v); // optimistic
    setSaving(true);
    api
      .setSettings({ traffic_capture: v })
      .then((s) => {
        apply(s);
        // 捕获开关一变，② 的链路就变了，旧结果不能留。
        clearEgressReport();
      })
      .catch(() => setTrafficCapture(!v)) // revert on failure
      .finally(() => setSaving(false));
  };

  const toggleInjectPlanner = (v: boolean) => {
    setInjectPlanner(v); // optimistic
    api
      .setSettings({ constraints_inject_planner: v })
      .then(apply)
      .catch(() => setInjectPlanner(!v)); // revert on failure
  };

  const toggleAgentTrafficBinding = (v: boolean) => {
    setAgentTrafficBinding(v);
    setSaving(true);
    api
      .setSettings({ agent_traffic_binding: v })
      .then((s) => {
        apply(s);
        toast.success(v ? "已开启 Agent 自动绑定流量" : "已关闭 Agent 自动绑定流量");
      })
      .catch((e) => {
        setAgentTrafficBinding(!v);
        toast.error(`保存失败：${(e as Error).message}`);
      })
      .finally(() => setSaving(false));
  };

  const toggleInjectWorker = (v: boolean) => {
    setInjectWorker(v); // optimistic
    api
      .setSettings({ constraints_inject_worker: v })
      .then(apply)
      .catch(() => setInjectWorker(!v)); // revert on failure
  };

  // 保存流量保留策略：天数 0=不按时间清理，上限 0=不限。UI 用 MB，接口用字节。
  const saveTrafficPolicy = () => {
    const days = Number(trafficDays);
    const mb = Number(trafficMaxMB);
    if (!Number.isInteger(days) || days < 0 || days > 365) {
      toast.error("保留天数需是 0 到 365 之间的整数（0 = 不按时间清理）");
      return;
    }
    if (!Number.isFinite(mb) || mb < 0) {
      toast.error("上限需是不小于 0 的数字（MB，0 = 不限）");
      return;
    }
    setSavingTrafficPolicy(true);
    api
      .setSettings({
        traffic_retention_days: days,
        traffic_max_bytes: Math.round(mb * 1048576),
        traffic_head_only_hosts: trafficHeadOnly,
        traffic_skip_hosts: trafficSkip,
      })
      .then((s) => {
        apply(s);
        toast.success("流量保留策略已保存，后台清理会按新策略执行");
      })
      .catch((e) => toast.error(`保存失败：${(e as Error).message}`))
      .finally(() => setSavingTrafficPolicy(false));
  };

  const toggleNoaCompaction = (v: boolean) => {
    setNoaCompaction(v); // optimistic
    api
      .setSettings({ noa_compaction: v })
      .then((s) => {
        apply(s);
        toast.success(v ? "已开启 noa 上下文压缩（对之后启动的运行生效）" : "已关闭 noa 上下文压缩（恢复内置压缩）");
      })
      .catch((e) => {
        setNoaCompaction(!v); // revert on failure
        toast.error(`保存失败：${(e as Error).message}`);
      });
  };

  const toggleAutoTitle = (key: "task_auto_title_enabled" | "chat_auto_title_enabled", value: boolean) => {
    const setter = key === "task_auto_title_enabled" ? setTaskAutoTitleEnabled : setChatAutoTitleEnabled;
    const patch: Partial<Settings> =
      key === "task_auto_title_enabled"
        ? { task_auto_title_enabled: value }
        : { chat_auto_title_enabled: value };
    setter(value);
    api
      .setSettings(patch)
      .then(apply)
      .catch((e) => {
        setter(!value);
        toast.error("保存失败：" + (e as Error).message);
      });
  };

  // Persist a web-search patch (enable and/or backend). Optimistic with refetch.
  const saveWebSearch = (patch: Partial<Settings>) => {
    setSaving(true);
    api
      .setSettings(patch)
      .then((s) => {
        apply(s);
        toast.success("已保存网络搜索配置");
      })
      .catch((e) => {
        toast.error("保存失败：" + (e as Error).message);
        api
          .settings()
          .then(apply)
          .catch(() => undefined);
      })
      .finally(() => setSaving(false));
  };

  const addWebSearchKeys = (provider: "tavily" | "exa") => {
    const raw = provider === "tavily" ? tavilyKeyInput : exaKeyInput;
    const keys = raw
      .split(/[\n,;]+/)
      .map((s) => s.trim())
      .filter(Boolean);
    if (keys.length === 0) return;
    setSavingKey(true);
    const patch: Partial<Settings> =
      provider === "tavily" ? { web_search_tavily_keys_add: keys } : { web_search_exa_keys_add: keys };
    api
      .setSettings(patch)
      .then((s) => {
        apply(s);
        if (provider === "tavily") setTavilyKeyInput("");
        else setExaKeyInput("");
        toast.success(`已添加 ${keys.length} 个 ${provider === "tavily" ? "Tavily" : "Exa"} API Key`);
      })
      .catch((e) => toast.error("保存失败：" + (e as Error).message))
      .finally(() => setSavingKey(false));
  };

  const removeWebSearchKey = (provider: "tavily" | "exa", id: string) => {
    setSavingKey(true);
    const patch: Partial<Settings> =
      provider === "tavily" ? { web_search_tavily_keys_remove: [id] } : { web_search_exa_keys_remove: [id] };
    api
      .setSettings(patch)
      .then((s) => {
        apply(s);
        toast.success("已移除 API Key");
      })
      .catch((e) => toast.error("移除失败：" + (e as Error).message))
      .finally(() => setSavingKey(false));
  };

  // 节点列表操作：添加 / 删除 / 上移下移（顺序即优先级，第一条生效）。
  const addProxyNode = () => {
    const url = newProxy.trim();
    if (!url) return;
    if (!/^(https?|socks5h?):\/\//i.test(url)) {
      toast.error("地址需要以 http:// / https:// / socks5:// 开头");
      return;
    }
    if (proxyList.includes(url)) {
      toast.error("这条节点已经在列表里了");
      return;
    }
    setProxyList([...proxyList, url]);
    setNewProxy("");
  };
  const removeProxyNode = (url: string) => setProxyList(proxyList.filter((u) => u !== url));
  const moveProxyNode = (index: number, delta: number) => {
    const next = [...proxyList];
    const target = index + delta;
    if (target < 0 || target >= next.length) return;
    [next[index], next[target]] = [next[target], next[index]];
    setProxyList(next);
  };
  const testProxyNode = (url: string) => {
    setNodeTest((m) => ({ ...m, [url]: { testing: true } }));
    api
      .testEgressProxyOne(url)
      .then((r) =>
        setNodeTest((m) => ({
          ...m,
          [url]: { testing: false, ok: r.ok, exit: r.exit_ip, err: r.error },
        })),
      )
      .catch((e) => setNodeTest((m) => ({ ...m, [url]: { testing: false, ok: false, err: (e as Error).message } })));
  };

  const saveGlobalProxy = () => {
    setSavingGlobalProxy(true);
    const joined = proxyList.join("\n");
    api
      .setSettings({ global_proxy: joined, platform_ip: platformIpInput.trim() })
      .then((s) => {
        apply(s);
        // 保存后链路变了，旧结果（尤其"尚未保存"）立刻失效。
        clearEgressReport();
        if (showEgressIp) void probeEgress().catch(() => undefined);
        toast.success(joined ? `已保存 ${proxyList.length} 条代理节点（顺序即优先级）` : "已清除全部代理节点（改为直连）");
      })
      .catch((e) => toast.error("保存失败：" + (e as Error).message))
      .finally(() => setSavingGlobalProxy(false));
  };

  const saveEgressMode = (value: EgressMode) => {
    api.setSettings({ egress_mode: value }).then(apply).catch((e) => toast.error(`保存失败：${(e as Error).message}`));
  };

  // 测表单里当前的值，不要求先保存；后端返回直连 / 经代理两条。
  const testEgress = () => {
    const seq = egressSeq.current.begin();
    setEgressReport(null);
    api
      .testEgressProxy({
        global_proxy: proxyList[0] ?? "",

        ...(egressProbeUrl.trim() ? { probe_url: egressProbeUrl.trim() } : {}),
      })
      .then((rep) => {
        if (!egressSeq.current.isCurrent(seq)) return; // 期间改过配置，这份结果已经过期
        setEgressReport(rep);
        if (rep.ok) {
          // 先取 ②：直连那行永远成功，先命中它会把直连 IP 当成出口报出去。
          const hit =
            rep.checks.find((c) => c.key === "global" && !c.skipped && c.result.ok) ??
            rep.checks.find((c) => !c.skipped && c.result.ok);
          toast.success(hit?.result.exit_ip ? `出口 IP ${hit.result.exit_ip}` : "探测通过");
        } else {
          toast.error("出口探测失败");
        }
      })
      .catch((e) => {
        if (egressSeq.current.isCurrent(seq)) toast.error("探测失败：" + (e as Error).message);
      })
      .finally(() => {
        egressSeq.current.finish(seq);
      });
  };

  const toggleEgressVisibility = async (nextEnabled: boolean) => {
    setSavingEgressVisibility(true);
    try {
      await setShowEgressIp(nextEnabled);
      toast.success(nextEnabled ? "已在顶栏显示出口 IP" : "已关闭顶栏出口 IP显示");
    } catch (e) {
      toast.error("保存顶栏出口 IP设置失败：" + (e as Error).message);
    } finally {
      setSavingEgressVisibility(false);
    }
  };

  // Run a real "test" search through the saved pool (Tavily → Exa → ddgs) with the
  // form's current proxy. Toasts which provider answered or the aggregated error.
  const runTest = () => {
    setTesting(true);
    api
      .testWebSearch({
        web_search_proxy: proxyInput.trim(),
      })
      .then((r) => {
        if (r.ok) toast.success(`搜索测试成功 · ${r.backend} 返回 ${r.count} 条结果`);
        else toast.error("搜索测试失败：" + (r.error || "未知错误"));
      })
      .catch((e) => toast.error("搜索测试失败：" + (e as Error).message))
      .finally(() => setTesting(false));
  };

  const saveCredentialOptions = async (patch: Partial<Settings>) => {
    setSavingCredentials(true);
    try {
      const s = await api.setSettings(patch);
      setCredentialAgent(!!s.credential_agent_enabled);
      setCredentialBinding(!!s.credential_traffic_binding);
      setIntelligenceEnabled(!!s.task_intelligence_enabled);
      toast.success("凭据处理设置已保存");
    } catch (e) {
      toast.error("保存失败：" + (e as Error).message);
    } finally {
      setSavingCredentials(false);
    }
  };
  return (
    <div className="flex flex-1 flex-col gap-4 md:gap-6">
      <div>
        <h1 className="text-xl font-semibold tracking-tight">系统配置</h1>
        <p className="text-muted-foreground text-sm">全局运行时开关</p>
      </div>

      {/* 多列而非 grid：网络搜索卡片比其余高数倍，且高度随所选后端变化（brave/tavily
          的 key 输入是条件渲染）。grid 会按最高的一张撑满整行、在旁边留下大片空白，
          多列则自动按内容高度平衡填充。卡片间距靠 mb 而非 gap——多列布局下
          column-gap 只管列间距，行间距要由子元素自己给。 */}
      <div className="columns-1 gap-4 md:gap-6 lg:columns-2">
        <UpdateCard />
        <BasicAuthCard />

        <Card className="mb-4 break-inside-avoid md:mb-6">
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <RadioTowerIcon className="size-4" />
              流量捕获
            </CardTitle>
            <CardDescription>
              开启后，所有 Agent 的 HTTP 流量经记录代理全量落库，并向 Agent 注入 traffic_search / traffic_get
              工具与代理配置（提示词含代理说明）。
              <br />
              关闭（默认）时不记录任何流量：Agent
              <b>不会</b>拿到代理配置与流量工具，提示词也<b>不含</b>代理相关内容。切换后会即时重建 Agent 生效。
            </CardDescription>
          </CardHeader>
          <CardContent className="flex items-center justify-between gap-4">
            <Label htmlFor="traffic-capture" className="text-sm font-normal text-muted-foreground">
              {trafficCapture ? "已开启 · 正在记录流量并注入代理" : "已关闭 · 不记录、不注入代理"}
            </Label>
            <Switch
              id="traffic-capture"
              checked={trafficCapture}
              disabled={!loaded || saving}
              onCheckedChange={toggleTraffic}
            />
          </CardContent>
        </Card>

        <Card className="mb-4 break-inside-avoid md:mb-6">
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <RadioTowerIcon className="size-4" />
              流量保留策略
            </CardTitle>
            <CardDescription>
              流量库是唯一没有天然上限的存储，长期运行必须给天花板，否则它会和 PostgreSQL 抢同一块盘。
              <br />
              <b>保留天数</b>只作用于「不属于任何任务资产」的主机（DNS 解析、OAST、出口 IP 检测、公共镜像等），
              任务自己的主机保留到任务删除。超出<b>上限</b>时，从最旧的非任务主机开始删。
              <br />
              <b>只存头主机</b>不保存 body（体积与全文索引的大头），<b>完全不记录主机</b>连索引都不写。
              换行或逗号分隔。
            </CardDescription>
          </CardHeader>
          <CardContent className="flex flex-col gap-3">
            <div className="grid grid-cols-2 gap-3">
              <label className="flex flex-col gap-1 text-xs">
                <span className="text-muted-foreground">保留天数（0 = 不按时间清理）</span>
                <Input
                  inputMode="numeric"
                  value={trafficDays}
                  onChange={(e) => setTrafficDays(e.target.value)}
                  disabled={!loaded || savingTrafficPolicy}
                />
              </label>
              <label className="flex flex-col gap-1 text-xs">
                <span className="text-muted-foreground">上限 MB（0 = 不限，3072 = 3GB）</span>
                <Input
                  inputMode="numeric"
                  value={trafficMaxMB}
                  onChange={(e) => setTrafficMaxMB(e.target.value)}
                  disabled={!loaded || savingTrafficPolicy}
                />
              </label>
            </div>
            <label className="flex flex-col gap-1 text-xs">
              <span className="text-muted-foreground">只存头主机（不保存 body）</span>
              <Input
                value={trafficHeadOnly}
                onChange={(e) => setTrafficHeadOnly(e.target.value)}
                placeholder="dns.google, cloudflare-dns.com, api.ipify.org"
                disabled={!loaded || savingTrafficPolicy}
              />
            </label>
            <label className="flex flex-col gap-1 text-xs">
              <span className="text-muted-foreground">完全不记录主机</span>
              <Input
                value={trafficSkip}
                onChange={(e) => setTrafficSkip(e.target.value)}
                placeholder="例如 内部探活域名"
                disabled={!loaded || savingTrafficPolicy}
              />
            </label>
            <div className="flex justify-end">
              <Button size="sm" onClick={saveTrafficPolicy} disabled={!loaded || savingTrafficPolicy}>
                {savingTrafficPolicy ? "保存中…" : "保存策略"}
              </Button>
            </div>
          </CardContent>
        </Card>

        <Card className="mb-4 break-inside-avoid md:mb-6">
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <RadioTowerIcon className="size-4" />
              Agent 自动绑定流量
            </CardTitle>
            <CardDescription id="agent-traffic-binding-description">
              默认关闭。开启后，漏洞入库时触发的报告 Agent 会核对已有 HTTP 请求/响应，关联对应流量后再编写报告。
              <b>查阅数据包及额外的工具调用会增加 Token 消耗。</b>
              <br />
              TCP、未抓包或没有匹配流量时仍可正常上报。此开关不影响流量捕获、人工绑定及已保存证据的查看。 对下一轮 Agent
              生效；关闭后会立即拒绝新的自动绑定。
            </CardDescription>
          </CardHeader>
          <CardContent className="flex items-center justify-between gap-4">
            <Label htmlFor="agent-traffic-binding" className="text-sm font-normal text-muted-foreground">
              {agentTrafficBinding ? "已开启 · 会增加 Token 消耗" : "已关闭 · 可继续人工绑定"}
            </Label>
            <Switch
              id="agent-traffic-binding"
              aria-describedby="agent-traffic-binding-description"
              checked={agentTrafficBinding}
              disabled={!loaded || saving}
              onCheckedChange={toggleAgentTrafficBinding}
            />
          </CardContent>
        </Card>

        <Card className="mb-4 break-inside-avoid md:mb-6">
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <RadioTowerIcon className="size-4" />
              全局代理
            </CardTitle>
            <CardDescription>
              所有 Agent 的<b>目标流量</b>按下方出口策略处理。支持 <b>http / https / socks5</b>，可带{" "}
              <code>user:pass</code> 认证。留空=直连。
              <br />
              开启<b>流量捕获</b>时，它按出口策略作为记录代理的<b>上游</b>；关闭捕获时，直接注入
              Agent 的 bash / WebFetch 出网。与网络搜索代理、LLM 代理相互独立。
              <br />
              配了<b>多落地</b>（见下方「多落地部署」）时，这里是<b>兜底</b>：某用途没有绑定落地时，
              先回退到「通用出站」落地，再回退到这里。
               <br />
               这里支持<b>多节点</b>（一行一个，顺序即优先级）：看门狗逐条探活，当前节点失联会自动切到下一条；
               <b>全部不可用时会停掉所有任务</b>，绝不让流量改从平台本机 IP 出去。
              <br />
              <b>提示</b>：socks5 在<b>关闭捕获</b>时依赖各命令行工具对 <code>ALL_PROXY</code> 的支持——curl
              可用，python urllib 等会直接报错； 若主要用 socks5，建议开启流量捕获——此路径由 MITM
              亲自拨号，工具无感知、稳定生效。
            </CardDescription>
          </CardHeader>
          <CardContent className="flex flex-col gap-2">
            <Label htmlFor="platform-ip" className="text-sm font-normal text-muted-foreground">
              平台 IP（顶栏显示用；宿主机公网入口，强制代理下无法直连探测，填了就显示它）
            </Label>
            <div className="flex flex-wrap items-center gap-2">
              <Input
                id="platform-ip"
                className="min-w-0 flex-1 font-mono text-xs"
                autoComplete="off"
                placeholder="139.177.151.166"
                value={platformIpInput}
                disabled={!loaded || savingGlobalProxy}
                onChange={(e) => setPlatformIpInput(e.target.value)}
              />
            </div>
            <Label htmlFor="global-proxy-add" className="text-sm font-normal text-muted-foreground">
              代理节点（第 1 条生效，失联自动切下一条）
            </Label>
            <div className="flex flex-wrap items-center gap-2">
              <Input
                id="global-proxy-add"
                className="min-w-0 flex-1 font-mono text-xs"
                autoComplete="off"
                placeholder="socks5://user:pass@host:1080"
                value={newProxy}
                disabled={!loaded || savingGlobalProxy}
                onChange={(e) => setNewProxy(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") {
                    e.preventDefault();
                    addProxyNode();
                  }
                }}
              />
              <Button type="button" variant="outline" onClick={addProxyNode} disabled={!loaded || savingGlobalProxy}>
                添加节点
              </Button>
              <Button type="button" onClick={saveGlobalProxy} disabled={!loaded || savingGlobalProxy}>
                {savingGlobalProxy ? "保存中…" : "保存"}
              </Button>
              <Button
                type="button"
                variant="outline"
                onClick={testEgress}
                disabled={!loaded || egressTesting || proxyList.length === 0}
              >
                {egressTesting ? "测试中…" : "测试首条"}
              </Button>
            </div>

            {proxyList.length === 0 ? (
              <p className="text-muted-foreground text-xs">
                还没有节点。强制代理模式下没有节点时任务无法出网，请至少添加一条。
              </p>
            ) : (
              <ul className="flex flex-col gap-1">
                {proxyList.map((u, i) => {
                  const live = proxyNodes.find((n) => n.url === u);
                  const t = nodeTest[u];
                  const ok = t?.ok !== undefined ? t.ok : live?.healthy;
                  const exitIP = t?.exit ?? live?.exit_ip;
                  const err = t?.err ?? live?.error;
                  return (
                    <li
                      key={u}
                      className="flex flex-wrap items-center gap-2 rounded-md border px-2 py-1 text-xs"
                    >
                      <span className="w-4 shrink-0 text-center font-mono text-muted-foreground">{i + 1}</span>
                      <span
                        className={
                          ok
                            ? "size-2 shrink-0 rounded-full bg-emerald-500"
                            : ok === false
                              ? "size-2 shrink-0 rounded-full bg-red-500"
                              : "size-2 shrink-0 rounded-full bg-muted"
                        }
                      />
                      <span className="min-w-0 flex-1 truncate font-mono">{maskProxy(u)}</span>
                      {i === 0 && <span className="shrink-0 text-emerald-600 dark:text-emerald-400">生效中</span>}
                      {exitIP && <span className="shrink-0 text-muted-foreground">出口 {exitIP}</span>}
                      {ok === false && err && (
                        <span className="min-w-0 max-w-48 truncate text-red-600 dark:text-red-400">{err}</span>
                      )}
                      <div className="ml-auto flex shrink-0 items-center gap-1">
                        <Button
                          type="button"
                          variant="ghost"
                          className="h-7 px-2"
                          title="上移（提高优先级）"
                          onClick={() => moveProxyNode(i, -1)}
                          disabled={i === 0}
                        >
                          ↑
                        </Button>
                        <Button
                          type="button"
                          variant="ghost"
                          className="h-7 px-2"
                          title="下移（降低优先级）"
                          onClick={() => moveProxyNode(i, 1)}
                          disabled={i === proxyList.length - 1}
                        >
                          ↓
                        </Button>
                        <Button
                          type="button"
                          variant="outline"
                          className="h-7 px-2"
                          onClick={() => testProxyNode(u)}
                          disabled={t?.testing}
                        >
                          {t?.testing ? "…" : "测试"}
                        </Button>
                        <Button
                          type="button"
                          variant="ghost"
                          className="h-7 px-2 text-red-600 dark:text-red-400"
                          onClick={() => removeProxyNode(u)}
                        >
                          删除
                        </Button>
                      </div>
                    </li>
                  );
                })}
              </ul>
            )}
            <p className="text-muted-foreground text-xs">
              顺序即优先级：保存后立刻探活，第 1 条健康就生效；它失联时看门狗 15 秒内切到下一条，
              正在跑的任务不中断；全部不可用则 60 秒后停掉所有任务。
            </p>
            <p className="text-muted-foreground text-xs">
              {egressModeStatus(egressMode, Boolean(globalProxyInput.trim()))}
            </p>
            <div className="flex flex-wrap items-center gap-2">
              <Label htmlFor="egress-mode" className="text-sm font-normal text-muted-foreground">出口策略</Label>
              <Select value={egressMode} onValueChange={(v) => saveEgressMode(v as typeof egressMode)}>
                <SelectTrigger id="egress-mode" className="w-56"><SelectValue /></SelectTrigger>
                <SelectContent>
                  <SelectItem value="force_proxy">强制代理（失败即阻断）</SelectItem>
                  <SelectItem value="proxy_fallback">代理优先，失败后直连</SelectItem>
                  <SelectItem value="direct">强制直连</SelectItem>
                </SelectContent>
              </Select>
            </div>
            <p className="text-muted-foreground text-xs">
              代理优先模式只对可安全重试的内置 HTTP 请求自动回退直连，避免重复提交带副作用的请求。
            </p>
            <div className="flex items-center justify-between gap-4 rounded-md border px-3 py-2">
              <div className="min-w-0">
                <Label htmlFor="show-egress-ip" className="text-sm font-normal">
                  在顶栏显示出口 IP
                </Label>
                <p className="text-muted-foreground text-xs">
                  开启后显示平台 IP 和全局代理 IP，使用已保存的全局代理探测。
                </p>
              </div>
              <Switch
                id="show-egress-ip"
                checked={showEgressIp}
                disabled={!settingsLoaded || savingEgressVisibility || egressProbeLoading}
                onCheckedChange={(checked) => void toggleEgressVisibility(checked)}
              />
            </div>
            {/* 紧贴结果区：用户看两行时正好需要它。细节放文档。 */}
            <p className="text-muted-foreground text-xs leading-relaxed">
              点<b>测试</b>会访问 IP 回显服务（默认 <code>api.ipify.org</code>，失败自动换{" "}
              <code>ifconfig.me</code>），它返回"这个请求从哪个 IP 来"。
              ① 是不走代理时的 IP，② 是经全局代理出网时的 IP。改完不用先保存，直接测。
            </p>
            {/* 内网里公网回显不可达，两行都会失败——不是代理坏了。 */}
            <details className="text-xs">
              <summary className="text-muted-foreground cursor-pointer select-none">
                自定义 IP 探测服务（可选）
              </summary>
              <div className="mt-2 flex flex-col gap-1">
                <Input
                  autoComplete="off"
                  placeholder="留空 = 使用默认的公共 IP 回显服务；内网可填 http://<内网IP>:<端口>/"
                  value={egressProbeUrl}
                  onChange={(e) => {
                    setEgressProbeUrl(e.target.value);
                    clearEgressReport();
                  }}
                />
                <span className="text-muted-foreground leading-relaxed">
                  自定义 IP 探测服务需返回纯文本 IP 或{" "}
                  <code>{'{"ip":"1.2.3.4"}'}</code> 格式的 JSON。
                  若内网环境下无法访问公网，或本机和内网代理共用同一个公网出口，
                  则可替换为内网 IP 探测服务，此时 ① 和 ② 的 IP 不同，就说明流量走了内网代理。
                </span>
              </div>
            </details>
            {egressReport && (
              <div className="flex flex-col gap-1 text-xs">
                {egressReport.checks.map((c) => {
                  // 经 MITM 时 via 是 HTTP（MITM 自己是代理），标出来会让人以为填错了。
                  const viaCapture = !!c.path && c.path !== egressReport.configured;
                  return (
                    <div key={c.key} className="flex flex-wrap items-center gap-x-2">
                      <span
                        className={
                          c.skipped
                            ? "text-muted-foreground"
                            : c.result.ok
                              ? "text-emerald-600"
                              : "text-destructive"
                        }
                      >
                        {c.skipped ? "—" : c.result.ok ? "✓" : "✗"}
                      </span>

                      <span
                        className="w-56 shrink-0"
                        title={
                          c.key === "direct"
                            ? "不经过任何代理，用来和 ② 对比"
                            : viaCapture
                              ? `实际探测地址：${c.path}（请求经流量捕获转发）`
                              : "经这个代理出去，不需要先保存"
                        }
                      >
                        {c.label}
                      </span>
                      {c.skipped ? (
                        <span className="text-muted-foreground">{c.skip_reason}</span>
                      ) : c.result.ok ? (
                        <span className="font-mono">
                          <span title="外界看到的出口 IP（探测站点回显的客户端地址）">
                            {c.result.exit_ip}
                          </span>{" "}
                          ·{" "}
                          <span title="从 NAXIA 发出请求到拿到响应的完整往返耗时；经代理时包含代理那一跳">
                            {c.result.latency_ms}ms
                          </span>
                          {c.result.via && c.result.via !== "direct" && !viaCapture && (
                            <span className="text-muted-foreground">
                              {" "}
                              · 经 {c.result.via_label ?? c.result.via}
                            </span>
                          )}
                        </span>
                      ) : (
                        // 只显示第一个地址的原因：refused=代理没开，timeout=出不了网。
                        <span className="text-destructive">
                          {c.result.probes?.find((p) => p.error)?.error ?? c.result.error}
                        </span>
                      )}
                    </div>
                  );
                })}
                {egressReport.warnings?.map((w) => (
                  <p key={w} className="text-amber-700">
                    ⚠ {w}
                  </p>
                ))}
              </div>
            )}
          </CardContent>
        </Card>

        {/* 多落地紧跟全局代理：两者是同一条决策链的两层（专用出口 vs 兜底）。 */}
        <LandingsCard />

        <Card className="mb-4 break-inside-avoid md:mb-6">
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <ShieldAlertIcon className="size-4" />
              操作约束注入
            </CardTitle>
            <CardDescription>
              开启后，把每个任务的<b>操作约束</b>（在任务总览「操作约束」里维护的 allow/deny 条目）拼进对应 Agent
              的系统提示，用来框定探索边界（如「仅测当前端口」「禁止爆破」）。
              <br />
              可分别控制注入到 <b>规划者（planner）</b>与 <b>执行者（worker）</b>
              ；默认都开。切换即时生效（下一轮读取），无需重建 Agent。关闭后该 Agent 不再看到约束。
            </CardDescription>
          </CardHeader>
          <CardContent className="flex flex-col gap-4">
            <div className="flex items-center justify-between gap-4">
              <Label htmlFor="inject-planner" className="text-sm font-normal text-muted-foreground">
                注入规划者（planner）{injectPlanner ? " · 已开启" : " · 已关闭"}
              </Label>
              <Switch
                id="inject-planner"
                checked={injectPlanner}
                disabled={!loaded}
                onCheckedChange={toggleInjectPlanner}
              />
            </div>
            <div className="flex items-center justify-between gap-4">
              <Label htmlFor="inject-worker" className="text-sm font-normal text-muted-foreground">
                注入执行者（worker）{injectWorker ? " · 已开启" : " · 已关闭"}
              </Label>
              <Switch
                id="inject-worker"
                checked={injectWorker}
                disabled={!loaded}
                onCheckedChange={toggleInjectWorker}
              />
            </div>
          </CardContent>
        </Card>

        <Card className="mb-4 break-inside-avoid md:mb-6">
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <FlaskConicalIcon className="size-4" />
              实验功能
            </CardTitle>
            <CardDescription>
              尚在验证中的机制，默认关闭。可能改变 Agent 行为或影响稳定性，请在了解影响后启用。
              <br />
              <b>noa 上下文压缩</b>：由模型主动压缩长对话历史（norma v0.4.0）。开启后平台接入的四类 Agent（
              <b>规划者 / 执行者 / 主 Agent / 对话</b>）改用 noa 接管上下文，取代内置压缩，
              压缩原文会归档到任务工作目录下便于回溯。切换即时生效（对之后启动的运行生效），无需重建 Agent；
              关闭后立即恢复内置压缩。
            </CardDescription>
          </CardHeader>
          <CardContent className="flex items-center justify-between gap-4">
            <Label htmlFor="noa-compaction" className="text-sm font-normal text-muted-foreground">
              noa 上下文压缩{noaCompaction ? " · 已开启" : " · 已关闭"}
            </Label>
            <Switch
              id="noa-compaction"
              checked={noaCompaction}
              disabled={!loaded}
              onCheckedChange={toggleNoaCompaction}
            />
          </CardContent>
        </Card>

        <Card className="mb-4 break-inside-avoid md:mb-6">
          <CardHeader>
            <CardTitle>自动标题</CardTitle>
            <CardDescription>为 Agent 创建的任务和对话首条消息生成简短标题。两个开关独立生效，默认关闭。</CardDescription>
          </CardHeader>
          <CardContent>
            <Field orientation="horizontal">
              <FieldContent>
                <FieldLabel htmlFor="task-auto-title">任务名称</FieldLabel>
                <FieldDescription>Agent 创建任务时自动生成任务名称；失败时保留未命名任务。</FieldDescription>
              </FieldContent>
              <Switch
                id="task-auto-title"
                checked={taskAutoTitleEnabled}
                disabled={!loaded}
                onCheckedChange={(value) => toggleAutoTitle("task_auto_title_enabled", value)}
              />
            </Field>
            <Field orientation="horizontal" className="mt-5">
              <FieldContent>
                <FieldLabel htmlFor="chat-auto-title">会话标题</FieldLabel>
                <FieldDescription>对话首条消息后自动生成会话标题；先显示消息截断文本，失败时保留截断标题。</FieldDescription>
              </FieldContent>
              <Switch
                id="chat-auto-title"
                checked={chatAutoTitleEnabled}
                disabled={!loaded}
                onCheckedChange={(value) => toggleAutoTitle("chat_auto_title_enabled", value)}
              />
            </Field>
          </CardContent>
        </Card>

        <Card className="mb-4 break-inside-avoid md:mb-6">
          <CardHeader>
            <CardTitle>任务情报</CardTitle>
            <CardDescription>自动记录任务中获取的凭据、重要线索和敏感数据，并保留来源证据。</CardDescription>
          </CardHeader>
          <CardContent>
            <Field orientation="horizontal">
              <FieldContent>
                <FieldLabel htmlFor="task-intelligence">Agent 自动记录</FieldLabel>
                <FieldDescription>
                  默认关闭。任务执行时上报凭据、重要线索和敏感数据，会增加任务 Agent 的提示与上报
                  Token。仅负责记录，不启动凭据整理。关闭后同时停用下方 Agent 与流量绑定，已有情报和整理结果仍可查看。
                </FieldDescription>
              </FieldContent>
              <Switch
                id="task-intelligence"
                checked={intelligenceEnabled}
                disabled={!loaded || savingIntelligence || savingCredentials}
                onCheckedChange={async (value) => {
                  setSavingIntelligence(true);
                  try {
                    const settings = await api.setSettings({ task_intelligence_enabled: value });
                    setIntelligenceEnabled(!!settings.task_intelligence_enabled);
                    setCredentialAgent(!!settings.credential_agent_enabled);
                    setCredentialBinding(!!settings.credential_traffic_binding);
                    toast.success(value ? "任务情报自动记录已开启" : "任务情报自动记录已关闭");
                  } catch (error) {
                    toast.error("保存失败：" + (error as Error).message);
                  } finally {
                    setSavingIntelligence(false);
                  }
                }}
              />
            </Field>
            <Field orientation="horizontal" className="mt-5">
              <FieldContent>
                <FieldLabel htmlFor="credential-agent">Agent 开关</FieldLabel>
                <FieldDescription>
                  默认关闭。独立整理已有和新增凭据，拆分并高亮账号、密码、Token 和
                  Cookie，不改变原始上报或验证状态。复杂文本会使用额外模型 Token；可解析的 JSON
                  无需模型。需先开启上方自动记录。模型可在「Agent → 凭据整理」中配置。
                </FieldDescription>
              </FieldContent>
              <Switch
                id="credential-agent"
                checked={credentialAgent}
                disabled={!loaded || savingCredentials || savingIntelligence || !intelligenceEnabled}
                onCheckedChange={(value) => void saveCredentialOptions({ credential_agent_enabled: value })}
              />
            </Field>
            {credentialAgent ? (
              <Field orientation="horizontal" className="mt-5">
                <FieldContent>
                  <FieldLabel htmlFor="credential-traffic">绑定流量</FieldLabel>
                  <FieldDescription>
                    默认关闭，仅在 Agent
                    开关开启时可用。核对已抓取流量中的资产与凭据，关联真实请求或响应并保存匹配片段；不主动登录，也不把匹配流量视为验证成功。关闭
                    Agent 时同时停用，已有绑定保留。
                  </FieldDescription>
                </FieldContent>
                <Switch
                  id="credential-traffic"
                  checked={credentialBinding}
                  disabled={!loaded || savingCredentials}
                  onCheckedChange={(value) => void saveCredentialOptions({ credential_traffic_binding: value })}
                />
              </Field>
            ) : null}
          </CardContent>
        </Card>

        <Card className="mb-4 break-inside-avoid md:mb-6">
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <SearchIcon className="size-4" />
              网络搜索
            </CardTitle>
            <CardDescription>
              这是网络搜索的<b>总开关</b>。开启后，才能在<b>每个 Agent 的配置</b>里单独启用
              <b>web_search</b>（返回标题/链接/摘要，抓取正文由 WebFetch 负责）。<br />
              搜索链路固定为 <b>Tavily → Exa → DuckDuckGo（ddgs）</b>：Tavily / Exa 各自配置多个 API Key
              自动轮询，遇到限流、额度耗尽或失效 Key 自动切换下一个 Key；两者全部不可用时才用无需 Key 的 ddgs 兜底。
            </CardDescription>
          </CardHeader>
          <CardContent className="flex flex-col gap-4">
            <div className="flex items-center justify-between gap-4">
              <Label htmlFor="web-search" className="text-sm font-normal text-muted-foreground">
                {webSearch ? "总开关已开启 · 可在各 Agent 配置里单独启用" : "已关闭 · 各 Agent 无法启用网络搜索"}
              </Label>
              <Switch
                id="web-search"
                checked={webSearch}
                disabled={!loaded || saving}
                onCheckedChange={(v) => {
                  setWebSearch(v);
                  saveWebSearch({ web_search_enabled: v });
                }}
              />
            </div>

            {webSearch && (
              <>
                <div className="flex flex-col gap-2 rounded-md border p-3">
                  <Label className="text-sm font-medium">
                    Tavily Search API Keys
                    <span className="text-muted-foreground ml-2 text-xs">多 Key 轮询 · 已配置 {tavilyKeys.length} 个</span>
                  </Label>
                  <div className="flex items-center gap-2">
                    <Input
                      type="password"
                      autoComplete="off"
                      placeholder="输入 Tavily API Key（tvly-…），可一次粘贴多个（换行/逗号分隔）"
                      value={tavilyKeyInput}
                      disabled={!loaded || savingKey}
                      onChange={(e) => setTavilyKeyInput(e.target.value)}
                      onKeyDown={(e) => {
                        if (e.key === "Enter") {
                          e.preventDefault();
                          addWebSearchKeys("tavily");
                        }
                      }}
                    />
                    <Button
                      type="button"
                      onClick={() => addWebSearchKeys("tavily")}
                      disabled={!loaded || savingKey || tavilyKeyInput.trim() === ""}
                    >
                      添加 Key
                    </Button>
                  </div>
                  {tavilyKeys.length === 0 ? (
                    <p className="text-xs text-amber-500">尚未配置 Tavily Key，主用搜索源不可用。</p>
                  ) : (
                    <div className="flex flex-col gap-1">
                      {tavilyKeys.map((k) => (
                        <div key={k.id} className="bg-muted/40 flex items-center justify-between gap-2 rounded px-2 py-1 text-xs">
                          <span className="font-mono">{k.hint}</span>
                          <span className="text-muted-foreground">
                            已用 {k.used}/{k.monthly_limit}
                            {" · "}
                            {k.status === "ok"
                              ? "可用"
                              : k.status === "idle"
                                ? "待用"
                                : k.status === "rate_limited"
                                  ? `限流冷却 ${k.cooldown_seconds ?? 0}s`
                                  : k.status === "quota_exhausted"
                                    ? "额度耗尽"
                                    : k.status === "invalid"
                                      ? "Key 无效"
                                      : "异常"}
                          </span>
                          <Button
                            type="button"
                            size="sm"
                            variant="ghost"
                            className="h-6 px-2 text-xs"
                            disabled={!loaded || savingKey}
                            onClick={() => removeWebSearchKey("tavily", k.id)}
                          >
                            删除
                          </Button>
                        </div>
                      ))}
                    </div>
                  )}
                  <p className="text-muted-foreground text-xs">
                    免费额度约 1,000 credits/月/账号（以官网当前为准）；每 Key 本地按 1,000 次/月计数，限流/失效自动跳过。
                  </p>
                </div>

                <div className="flex flex-col gap-2 rounded-md border p-3">
                  <Label className="text-sm font-medium">
                    Exa Search API Keys
                    <span className="text-muted-foreground ml-2 text-xs">多 Key 轮询 · 已配置 {exaKeys.length} 个</span>
                  </Label>
                  <div className="flex items-center gap-2">
                    <Input
                      type="password"
                      autoComplete="off"
                      placeholder="输入 Exa API Key，可一次粘贴多个（换行/逗号分隔）"
                      value={exaKeyInput}
                      disabled={!loaded || savingKey}
                      onChange={(e) => setExaKeyInput(e.target.value)}
                      onKeyDown={(e) => {
                        if (e.key === "Enter") {
                          e.preventDefault();
                          addWebSearchKeys("exa");
                        }
                      }}
                    />
                    <Button
                      type="button"
                      onClick={() => addWebSearchKeys("exa")}
                      disabled={!loaded || savingKey || exaKeyInput.trim() === ""}
                    >
                      添加 Key
                    </Button>
                  </div>
                  {exaKeys.length === 0 ? (
                    <p className="text-xs text-amber-500">尚未配置 Exa Key，备用搜索源不可用。</p>
                  ) : (
                    <div className="flex flex-col gap-1">
                      {exaKeys.map((k) => (
                        <div key={k.id} className="bg-muted/40 flex items-center justify-between gap-2 rounded px-2 py-1 text-xs">
                          <span className="font-mono">{k.hint}</span>
                          <span className="text-muted-foreground">
                            已用 {k.used}/{k.monthly_limit}
                            {" · "}
                            {k.status === "ok"
                              ? "可用"
                              : k.status === "idle"
                                ? "待用"
                                : k.status === "rate_limited"
                                  ? `限流冷却 ${k.cooldown_seconds ?? 0}s`
                                  : k.status === "quota_exhausted"
                                    ? "额度耗尽"
                                    : k.status === "invalid"
                                      ? "Key 无效"
                                      : "异常"}
                          </span>
                          <Button
                            type="button"
                            size="sm"
                            variant="ghost"
                            className="h-6 px-2 text-xs"
                            disabled={!loaded || savingKey}
                            onClick={() => removeWebSearchKey("exa", k.id)}
                          >
                            删除
                          </Button>
                        </div>
                      ))}
                    </div>
                  )}
                  <p className="text-muted-foreground text-xs">
                    免费额度约 $10/月/账号（以官网当前为准），平台按每 Key 100 次/月保守计数；限流/失效自动跳过。
                  </p>
                </div>

                <div className="bg-muted/30 flex items-center justify-between gap-2 rounded-md border p-3 text-xs">
                  <span>
                    <b>最后兜底：DuckDuckGo（ddgs，无需 Key）</b>
                  </span>
                  <span className="text-muted-foreground">
                    {ddgsStatus?.cooldown_seconds
                      ? `限流冷却中 ${ddgsStatus.cooldown_seconds}s`
                      : ddgsStatus?.status === "ok"
                        ? "上次可用"
                        : ddgsStatus?.status === "rate_limited"
                          ? "被限流"
                          : ddgsStatus?.status === "error"
                            ? "上次失败"
                            : "待用"}
                  </span>
                </div>

                <div className="flex flex-col gap-2">
                  <Label className="text-sm font-normal text-muted-foreground">搜索出口代理</Label>
                  <div className="flex items-center gap-2">
                    <Select
                      value={proxyInput === "" ? "__follow__" : proxyInput}
                      disabled={!loaded || saving}
                      onValueChange={(v) => {
                        const next = v === "__follow__" ? "" : v;
                        setProxyInput(next);
                        saveWebSearch({ web_search_proxy: next });
                      }}
                    >
                      <SelectTrigger className="w-full">
                        <SelectValue placeholder="跟随全局代理" />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value="__follow__">跟随全局代理（按顺序回落到可用落地）</SelectItem>
                        {proxyInput !== "" && !proxyList.includes(proxyInput) && (
                          <SelectItem value={proxyInput}>已失效（不在全局代理列表）</SelectItem>
                        )}
                        {proxyList.map((u) => (
                          <SelectItem key={u} value={u}>
                            {maskProxy(u)}
                          </SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                  </div>
                  {proxyInput !== "" && !proxyList.includes(proxyInput) && (
                    <div className="flex items-center justify-between gap-2 rounded-md border border-amber-500/40 p-2 text-xs text-amber-600 dark:text-amber-400">
                      <span>当前保存的代理已不在全局代理列表里（节点可能已删除或改过地址），搜索请求会失败。</span>
                      <Button
                        type="button"
                        size="sm"
                        variant="outline"
                        className="h-7 shrink-0"
                        onClick={() => {
                          setProxyInput("");
                          saveWebSearch({ web_search_proxy: "" });
                        }}
                      >
                        改为跟随全局代理
                      </Button>
                    </div>
                  )}
                  <p className="text-muted-foreground text-xs">
                    只能选择「全局代理」里的节点，或「跟随全局代理」（依次尝试 search 用途落地 → general 落地 → 全局代理）。
                    与记录流量的 MITM 代理无关；强制代理下搜索请求同样只经落地出网。
                  </p>
                </div>

                <div className="flex items-center justify-between gap-4 border-t pt-4">
                  <p className="text-muted-foreground text-xs">
                    用当前已保存的 Key 池与代理实际搜索一次「test」，顺序 Tavily → Exa → ddgs。
                  </p>
                  <Button
                    type="button"
                    variant="outline"
                    onClick={runTest}
                    disabled={!loaded || testing}
                    className="shrink-0"
                  >
                    {testing ? "测试中…" : "测试搜索"}
                  </Button>
                </div>
              </>
            )}
          </CardContent>
        </Card>

        <Card className="mb-4 break-inside-avoid md:mb-6">
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <RadioTowerIcon className="size-4" />
              自定义脚本 · Python 解释器
            </CardTitle>
            <CardDescription>
              自定义 <b>script</b> 类型工具用它跑 Python。开机会自动检测（python3 优先）；此处可手填 venv /
              特定版本的绝对路径，留空则运行时自动检测。
            </CardDescription>
          </CardHeader>
          <CardContent className="flex flex-col gap-3">
            <div className="flex items-center gap-2">
              <Input
                className="font-mono text-sm"
                placeholder="/usr/bin/python3（留空=自动检测）"
                value={pyInterp}
                disabled={!loaded || saving}
                onChange={(e) => setPyInterp(e.target.value)}
              />
              <Button variant="outline" onClick={detectPython} disabled={!loaded || saving}>
                重新检测
              </Button>
              <Button onClick={savePython} disabled={!loaded || saving}>
                保存
              </Button>
            </div>
          </CardContent>
        </Card>

        <Card className="mb-4 break-inside-avoid md:mb-6">
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <CpuIcon className="size-4" />
              工作并发 · Work Agent 数
            </CardTitle>
            <CardDescription>
              每个任务并发运行的工作 agent 数量（默认 3）。数值越大并发探测越多、消耗也越高。修改后
              <b>对之后启动的任务生效</b>，正在运行的任务不受影响。
            </CardDescription>
          </CardHeader>
          <CardContent className="flex flex-col gap-3">
            <div className="flex flex-col gap-2 rounded-md border p-3">
              <div className="flex items-center justify-between">
                <Label className="text-sm">多模型 Worker 池</Label>
                <Button
                  variant="outline"
                  size="sm"
                  onClick={addWorkerPool}
                  disabled={!loaded || !settingsLoaded || savingWorkers}
                >
                  添加模型池
                </Button>
              </div>
              {workerPools.map((pool, index) => {
                const selected = llmProfiles.find((profile) => profile.id === pool.profile_id);
                const placeholder =
                  selected?.name || (pool.profile_id ? `配置 #${pool.profile_id} 已删除/不可用` : "选择 LLM 配置");
                return (
                  // biome-ignore lint/suspicious/noArrayIndexKey: pool rows are edited in place and only deleted.
                  <div className="flex items-center gap-2" key={`${pool.profile_id}-${index}`}>
                    <Select
                      value={pool.profile_id || undefined}
                      disabled={!settingsLoaded || savingWorkers}
                      onValueChange={(value) =>
                        setWorkerPools((current) =>
                          current.map((item, itemIndex) =>
                            itemIndex === index ? { ...item, profile_id: value } : item,
                          ),
                        )
                      }
                    >
                      <SelectTrigger className="min-w-0 flex-1">
                        <SelectValue placeholder={placeholder} />
                      </SelectTrigger>
                      <SelectContent>
                        {!selected && pool.profile_id ? (
                          <SelectItem value={pool.profile_id}>配置 #{pool.profile_id} 已删除/不可用</SelectItem>
                        ) : null}
                        {llmProfiles.map((profile) => (
                          <SelectItem key={profile.id} value={profile.id}>
                            {profile.name} · {profile.model}
                          </SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                    <Input
                      type="number"
                      min={1}
                      className="w-24 font-mono text-sm"
                      value={pool.workers}
                      disabled={!settingsLoaded || savingWorkers}
                      onChange={(event) =>
                        setWorkerPools((current) =>
                          current.map((item, itemIndex) =>
                            itemIndex === index ? { ...item, workers: Number(event.target.value) } : item,
                          ),
                        )
                      }
                    />
                    <Button
                      variant="ghost"
                      size="sm"
                      disabled={!settingsLoaded || savingWorkers}
                      onClick={() => setWorkerPools((current) => current.filter((_, itemIndex) => itemIndex !== index))}
                    >
                      删除
                    </Button>
                  </div>
                );
              })}
              {workerPools.length > 0 ? (
                <div className="text-muted-foreground text-sm">
                  当前合计：{workerPools.reduce((sum, pool) => sum + (Number(pool.workers) || 0), 0)} 个 Worker 会话
                </div>
              ) : null}
            </div>
            <div className="flex items-center gap-2">
              <Input
                type="number"
                min={1}
                className="w-32 font-mono text-sm"
                placeholder="3"
                value={workers}
                disabled={!loaded || !settingsLoaded || savingWorkers || workerPools.length > 0}
                onChange={(e) => setWorkers(e.target.value)}
              />
              {workerPools.length > 0 ? (
                <span className="text-muted-foreground text-xs">已配置模型池时由各池数量决定并发。</span>
              ) : null}
              <Button onClick={saveWorkers} disabled={!loaded || !settingsLoaded || savingWorkers}>
                保存
              </Button>
            </div>
            {!settingsLoaded && loaded ? (
              <p className="text-destructive text-xs">设置加载失败，Worker 配置已锁定；刷新成功后才能编辑或保存。</p>
            ) : null}
          </CardContent>
        </Card>

        <Card className="mb-4 break-inside-avoid md:mb-6">
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <KeyboardIcon className="size-4" />
              会话输入框发送键位
            </CardTitle>
            <CardDescription>
              对话页与任务详情的主 Agent 会话输入框共用此设置，选择后立即生效、无需保存。
              <br />
              该偏好<b>只存在本浏览器</b>，不随账号同步，换浏览器或清理站点数据后需重新设置。
            </CardDescription>
          </CardHeader>
          <CardContent className="flex items-center justify-between gap-4">
            <Label htmlFor="chat-send-mode" className="text-sm font-normal text-muted-foreground">
              发送方式
            </Label>
            <Select value={sendMode} onValueChange={(v) => setChatSendMode(v as ChatSendMode)}>
              <SelectTrigger id="chat-send-mode" className="w-72">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {CHAT_SEND_MODE_OPTIONS.map((option) => (
                  <SelectItem key={option.value} value={option.value}>
                    {option.label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </CardContent>
        </Card>
      </div>
    </div>
  );
}
