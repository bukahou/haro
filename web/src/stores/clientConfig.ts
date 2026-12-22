"use client";

// 服务端给的业务参数（上传大小、字数上限、月上限的档位、版本……）：读一次，各页从这里取，⛔ 不在前端另写一份。
import { create } from "zustand";

import { getClientConfig } from "@/api/generated/me/me";
import type { ClientConfig } from "@/api/generated/model";

interface ClientConfigState {
  config: ClientConfig | null;
  load: () => Promise<void>;
}

// 没读到时隔多久再读（每次翻倍，最长一分钟）
const firstRetryMillis = 2000;
const longestRetryMillis = 60_000;

let reading = false;

export const useClientConfig = create<ClientConfigState>((set, get) => ({
  config: null, // null = 还没读到：⛔ 用到它的地方不能拿 0 顶替（0 天、0 张都是有意思的数）
  load: async () => {
    if (reading) return;
    reading = true;
    for (let wait = firstRetryMillis; !get().config; wait = Math.min(wait * 2, longestRetryMillis)) {
      try {
        set({ config: await getClientConfig() });
      } catch {
        await new Promise((resolve) => setTimeout(resolve, wait));
      }
    }
    reading = false;
  },
}));
