// 登录回来的地址说了什么：成功时令牌在 # 后面，失败时是 ?oidc_error=<错误码>。address 是整个地址，要在擦掉地址栏之前取；
// mine 是不是这个标签页自己发起的登录（见 takeLoginStarted）。
import type { Tokens } from "./session";

export function callbackResult(address: string, mine: boolean): { tokens: Tokens } | { error: string } {
  const { hash, searchParams } = new URL(address);
  const fragment = new URLSearchParams(hash.slice(1));
  const accessToken = fragment.get("access_token");
  const refreshToken = fragment.get("refresh_token");
  if (accessToken && refreshToken && mine) return { tokens: { accessToken, refreshToken } };
  return { error: searchParams.get("oidc_error") ?? (accessToken ? "not_started_here" : "missing") };
}
