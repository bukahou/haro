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

export type SessionEnd = "expired" | "closed";

interface SessionState {
  tokens: Tokens | null;
  loginId: string | null; // 每次登录一个新的：别的标签页据此看出是换了一次登录，还是同一次登录刷新了令牌
  signIn: (tokens: Tokens) => void;
  renew: (tokens: Tokens) => void; // 同一次登录换了新令牌
  // 没登录是因为什么：expired 令牌不能用了（很久没用、在别处全部退出了），closed 刚注销了账号；null 是自己登出、还没登录过。登录页照它说明
  ended: SessionEnd | null;
  signOut: (ended?: SessionEnd) => void;
}

export const useSession = create<SessionState>()(
  persist(
    (set) => ({
      tokens: null,
      loginId: null,
      ended: null,
      signIn: (tokens) => set({ tokens, loginId: crypto.randomUUID(), ended: null }),
      renew: (tokens) => set({ tokens }),
      signOut: (ended) => set({ tokens: null, loginId: null, ended: ended ?? null }),
    }),
    { name: "haro-session", storage: createJSONStorage(() => localStorage) },
  ),
);

// 某一刻的登录（发请求时、收到别的标签页的变化时）
export type Login = Pick<SessionState, "tokens" | "loginId">;

// rereadSession 重新读一次浏览器里存着的登录（别的标签页可能换过；persist 不会自己同步），返回是不是还是 before 那一次。
// 登出了、换了一次登录（可能是另一个人）时整页重来：前一个人的对话、日程还在内存里，只换令牌的话，按「后退」还看得到，
// 发的话会进后一个人的账号。
// ⛔ 别处不直接调 persist.rehydrate：不比一遍就读进来，晚到的 storage 事件再比就看不出变化了。
export async function rereadSession(before: Login): Promise<boolean> {
  await useSession.persist.rehydrate();
  const after = useSession.getState();
  if (before.tokens && !after.tokens) {
    window.location.replace("/login");
    return false;
  }
  if (before.loginId !== after.loginId) {
    window.location.replace("/");
    return false;
  }
  return true;
}

// 别的标签页登录 / 刷新 / 登出时，这边跟着换。
if (typeof window !== "undefined") {
  window.addEventListener("storage", (event) => {
    if (event.key === "haro-session") void rereadSession(useSession.getState());
  });
}
