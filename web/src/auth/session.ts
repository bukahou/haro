"use client";

// 登录的令牌（haro 发的访问令牌 + 刷新令牌）：⭐ 唯一的出处是这个 store，浏览器的 localStorage 只是它的持久化副本。
// ⛔ 别处不直接读写 localStorage 里的令牌（否则 persist 下次写回时会用内存里的旧值把新令牌盖掉）。
// 这个文件不引用接口代码（接口代码引用它，反过来会成环）。
import { create } from "zustand";
import { createJSONStorage, persist } from "zustand/middleware";

export interface Tokens {
  accessToken: string;
  refreshToken: string;
}

interface SessionState {
  tokens: Tokens | null;
  loginId: string | null; // 每次登录一个新的：别的标签页据此看出是换了一次登录，还是同一次登录刷新了令牌
  signIn: (tokens: Tokens) => void;
  renew: (tokens: Tokens) => void; // 同一次登录换了新令牌
  signOut: () => void;
}

export const useSession = create<SessionState>()(
  persist(
    (set) => ({
      tokens: null,
      loginId: null,
      signIn: (tokens) => set({ tokens, loginId: crypto.randomUUID() }),
      renew: (tokens) => set({ tokens }),
      signOut: () => set({ tokens: null, loginId: null }),
    }),
    { name: "haro-session", storage: createJSONStorage(() => localStorage) },
  ),
);

// 别的标签页登录 / 刷新 / 登出时，这边跟着换（persist 不会自己同步）。登出了、或者换了一次登录（可能是另一个人）时整页重来：
// 前一个人的对话、日程还在内存里，只换令牌的话，按「后退」还看得到。
if (typeof window !== "undefined") {
  window.addEventListener("storage", async (event) => {
    if (event.key !== "haro-session") return;
    const before = useSession.getState();
    await useSession.persist.rehydrate();
    const after = useSession.getState();
    if (before.tokens && !after.tokens) window.location.replace("/login");
    else if (before.loginId !== after.loginId) window.location.replace("/");
  });
}
