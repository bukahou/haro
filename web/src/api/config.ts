// App 接口的根地址：构建时由 NEXT_PUBLIC_API_URL 写进页面（next.config.ts 保证一定有）。
export const apiBaseURL = (process.env.NEXT_PUBLIC_API_URL ?? "").replace(/\/+$/, "");

// 登录入口（浏览器导航过去，不是 XHR）：client=web 让服务端登录完跳回网页的 /auth/callback；有邀请码时带上。
// 发起登录时在这个标签页记一笔，回来时核对（takeLoginStarted）：别人把带着他自己令牌的回调地址发过来，点开也登不进他的账号 ——
// 不然主人之后打的字、传的小票都会进那个人的账号。
const loginStartedKey = "haro-login-started";
const loginMaxMillis = 60 * 60 * 1000;

export const markLoginStarted = () => sessionStorage.setItem(loginStartedKey, String(Date.now()));

export function takeLoginStarted(): boolean {
  const started = Number(sessionStorage.getItem(loginStartedKey) ?? 0);
  sessionStorage.removeItem(loginStartedKey);
  return started > 0 && Date.now() - started < loginMaxMillis;
}

export function loginURL(invite?: string | null): string {
  const query = new URLSearchParams({ client: "web" });
  if (invite) {
    query.set("invite", invite);
  }
  return `${apiBaseURL}/api/v1/auth/oidc/start?${query.toString()}`;
}
