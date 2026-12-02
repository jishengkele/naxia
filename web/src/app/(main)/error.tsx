"use client";

// 页面级错误边界。
//
// 为什么需要：这套后台的每张设置卡片都是独立取数的，之前没有任何边界，
// 任意一张卡片在渲染时抛异常（例如本次 landings 的 routes=null 触发 .some()）
// 会让整棵 React 树卸载，用户看到的就是 Next 默认的 "This page couldn't load"，
// 既进不了页面也不知道是哪一块坏了。
//
// 这里把异常收敛到当前路由：显示可读的原因 + 重试，其余页面不受影响。
import * as React from "react";

import { Button } from "@/components/ui/button";

export default function RouteError({ error, reset }: { error: Error & { digest?: string }; reset: () => void }) {
  React.useEffect(() => {
    console.error("[route-error]", error);
  }, [error]);

  return (
    <div className="flex min-h-[60vh] flex-col items-center justify-center gap-4 p-8">
      <div className="flex max-w-xl flex-col gap-2 text-center">
        <h2 className="font-semibold text-lg">这个页面加载出错</h2>
        <p className="text-muted-foreground text-sm">
          页面某个区块渲染时抛了异常。可以重试；如果反复出现，把下面这段信息发给维护者。
        </p>
        <pre className="mt-2 max-h-48 overflow-auto rounded-md bg-muted p-3 text-left text-xs">
          {error.message}
          {error.digest ? `\n\ndigest: ${error.digest}` : ""}
        </pre>
      </div>
      <div className="flex gap-2">
        <Button type="button" onClick={() => reset()}>
          重试
        </Button>
        <Button type="button" variant="outline" onClick={() => window.location.reload()}>
          刷新页面
        </Button>
      </div>
    </div>
  );
}
