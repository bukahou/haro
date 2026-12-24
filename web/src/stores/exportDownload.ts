"use client";

// 正在下载的那一份导出：离开那一页也接着下，回来还看得到下了几成。刷新、关掉标签页就断了：还在下的时候浏览器先问一句。
import { create } from "zustand";

import messages from "../../messages/zh.json";

import { DownloadBroken, ExportDownload, type DownloadProgress } from "@/api/exportDownload";
import type { DataExport } from "@/api/generated/model";
import { problemMessage } from "@/api/problem";
import { useSession } from "@/auth/session";
import { openSink, SinkCancelled, type SinkKind } from "@/lib/downloadSink";

export type DownloadPhase = "idle" | "running" | "broken" | "done" | "failed";

export interface ExportDownloadState {
  phase: DownloadPhase;
  exportId: string | null; // 下的是哪一份
  progress: DownloadProgress | null;
  kind: SinkKind | null;
  error: string | null;
  start: (ready: DataExport) => Promise<void>;
  resume: () => Promise<void>;
  cancel: () => void;
}

const idle = { phase: "idle", exportId: null, progress: null, kind: null, error: null } as const;

let current: { download: ExportDownload; stop: AbortController; drop: () => Promise<void> } | null = null;

// 没存成是为什么：浏览器给的地方不够、硬盘满了时，浏览器自己的说明是英文
function reasonOf(failure: unknown): string {
  return failure instanceof DOMException && failure.name === "QuotaExceededError" ? messages.export.noRoom : problemMessage(failure);
}

// 做好的那天（这台设备上的日子），和服务端起的名字一样的写法
function fileNameOf(ready: DataExport): string {
  const made = new Date(ready.created_at);
  const two = (part: number) => String(part).padStart(2, "0");
  return `haro-${made.getFullYear()}${two(made.getMonth() + 1)}${two(made.getDate())}.zip`;
}

export const useExportDownload = create<ExportDownloadState>((set, get) => {
  const run = async () => {
    const mine = current;
    if (!mine) return;
    set({ phase: "running", error: null });
    try {
      await mine.download.run(mine.stop.signal);
      if (current === mine) set({ phase: "done" });
    } catch (failure) {
      if (current !== mine) return; // 点了不下了
      const broken = failure instanceof DownloadBroken;
      set({ phase: broken ? "broken" : "failed", error: broken ? null : reasonOf(failure) });
      if (!broken) current = null;
    }
  };
  return {
    ...idle,
    start: async (ready) => {
      if (get().phase === "running") return;
      if (current) await current.drop(); // 断了没接上的那一份：从头再下就不要它了
      current = null;
      let sink;
      try {
        sink = await openSink(fileNameOf(ready), "application/zip", ".zip");
      } catch (failure) {
        if (!(failure instanceof SinkCancelled)) set({ ...idle, phase: "failed", exportId: ready.export_id, error: reasonOf(failure) });
        return;
      }
      const download = new ExportDownload(sink, ready.bytes ?? 0, (progress) => current?.download === download && set({ progress }));
      current = { download, stop: new AbortController(), drop: sink.discard };
      set({ ...idle, exportId: ready.export_id, kind: sink.kind });
      await run();
    },
    resume: run,
    cancel: () => {
      const dropped = current;
      current = null;
      set(idle);
      dropped?.stop.abort();
      if (dropped) void dropped.drop();
    },
  };
});

let owner: string | null = null;
const askBeforeLeaving = (event: BeforeUnloadEvent) => {
  if (useSession.getState().loginId === owner) event.preventDefault(); // 换了人登录、登出了要整页重来的不问
};
if (typeof window !== "undefined") {
  let asking = false;
  useExportDownload.subscribe(({ phase }) => {
    const held = phase === "running" || phase === "broken";
    if (held === asking) return;
    asking = held;
    owner = useSession.getState().loginId;
    window[held ? "addEventListener" : "removeEventListener"]("beforeunload", askBeforeLeaving as EventListener);
  });
}
