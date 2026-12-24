"use client";

// 刚在这一页注销的：服务端的回答是最后一次（令牌同时作废），显示完就是退出登录了。只在内存里。
import { create } from "zustand";

import { closeAccountNow } from "@/api/closeAccount";
import type { AccountClosing } from "@/api/generated/model";
import { useSession } from "@/auth/session";
import { forgetKept } from "@/lib/downloadSink";

interface ClosedState {
  closed: AccountClosing | null;
  close: (displayName: string) => Promise<void>;
}

export const useClosed = create<ClosedState>((set) => ({
  closed: null,
  close: async (displayName) => {
    set({ closed: await closeAccountNow({ display_name: displayName }) }); // 先记下再清登录：外壳看到没登录时才知道去哪（(tabs)/layout.tsx）
    void forgetKept(true);
    useSession.getState().signOut("closed");
  },
}));
