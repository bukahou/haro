// 接口请求的唯一出口（orval 生成的函数都经 apiRequest）：带上访问令牌和界面语言；访问令牌过期（401）时用刷新令牌换一对新的、
// 重发一次；刷新也失败就登出、回登录页。
//
// ⚠️ 刷新令牌用一次就作废，再用旧的会被服务端当成被盗、整串作废（所有登录都掉）。所以刷新必须「整个浏览器同时只有一次」：
//   - 同一个页面里并发的 401 共用同一次刷新（refreshing）；
//   - 几个标签页之间用 Web Locks 排队，拿到锁后重新读一次令牌：等锁期间别的标签页可能已经换过了，⛔ 不能拿旧的刷新令牌再去换。
// 别的标签页换了一次登录（可能是另一个人）时不重发：这个请求是前一次登录的，整页重来（rereadSession）。
import axios, { AxiosError, type AxiosRequestConfig, type AxiosResponse } from "axios";

import { rereadSession, useSession, type Login, type Tokens } from "@/auth/session";

import { leaveIfClosing } from "./closing";
import { apiBaseURL } from "./config";

const requestMillis = 30_000;
// 可以重复的查询参数按契约写成 blocks=change&blocks=…（axios 默认写成 blocks[]=…，服务端认不出来）
const client = axios.create({ baseURL: apiBaseURL, timeout: requestMillis, paramsSerializer: { indexes: null } });

// 上传（图片）按大小多给时间：上行每秒只有 50 KB 也传得完；一律 30 秒的话，几张大照片永远交不上
const slowestUploadBytesPerMilli = 50;
function timeoutOf(data: unknown): number {
  let bytes = 0;
  if (data instanceof Blob) bytes = data.size;
  if (data instanceof FormData) for (const value of data.values()) bytes += typeof value === "string" ? value.length : value.size;
  return requestMillis + bytes / slowestUploadBytesPerMilli;
}

// 界面语言（服务端按它给错误说明、分类名这些文字）。先只有中文。
export const interfaceLanguage = "zh";

let refreshing: Promise<Tokens | null> | null = null;

async function withBrowserLock<T>(work: () => Promise<T>): Promise<T> {
  const locks = typeof window !== "undefined" ? window.navigator.locks : undefined;
  if (!locks?.request) {
    return work(); // 没有 Web Locks 的浏览器：只在本页内防并发
  }
  return locks.request("haro-token-refresh", work);
}

// refreshTokens 换一对新令牌；used 是发这次失败的请求那一刻的登录（令牌已经被别人换过了就直接用新的）。换不成、已经不是那次登录时
// 返回 null。事件流（stream.ts）不走 axios，401 时也调它，所以导出。
export async function refreshTokens(used: Login): Promise<Tokens | null> {
  const current = useSession.getState();
  if (current.loginId !== used.loginId) {
    return null;
  }
  if (current.tokens && current.tokens.accessToken !== used.tokens?.accessToken) {
    return current.tokens;
  }
  refreshing ??= withBrowserLock(async () => {
    if (!(await rereadSession(used))) { // 拿到锁后重新读：别的标签页可能刚换过
      return null;
    }
    const latest = useSession.getState().tokens;
    if (!latest) {
      return null;
    }
    if (latest.accessToken !== used.tokens?.accessToken) {
      return latest;
    }
    try {
      const response = await axios.post(`${apiBaseURL}/api/v1/auth/refresh`, { refresh_token: latest.refreshToken },
        { timeout: 15_000 });
      const tokens = { accessToken: response.data.access_token as string, refreshToken: response.data.refresh_token as string };
      useSession.getState().renew(tokens);
      return tokens;
    } catch (error) {
      if (error instanceof AxiosError && error.response?.status === 401) {
        useSession.getState().signOut("expired"); // 刷新令牌也不认了：重新登录
      }
      return null;
    }
  }).finally(() => {
    refreshing = null;
  });
  return refreshing;
}

// 要文件（responseType: "blob"）的请求出错时，说明也被当成文件收了下来：读回成 problem，给人看的才是服务端写的那一句
async function readProblem(error: unknown): Promise<unknown> {
  if (error instanceof AxiosError && error.response?.data instanceof Blob && error.response.data.type.includes("json")) {
    try {
      error.response.data = JSON.parse(await error.response.data.text());
    } catch {
      // 断在半路的：没有说明可给
    }
  }
  leaveIfClosing(error);
  return error;
}

// apiRequest 是 orval 的 mutator：生成的函数都调它。
export async function apiRequest<T>(config: AxiosRequestConfig): Promise<T> {
  return (await apiResponse<T>(config)).data;
}

// apiResponse 连响应头一起给（文件名写在头里的下载）
export async function apiResponse<T>(config: AxiosRequestConfig): Promise<AxiosResponse<T>> {
  const send = (accessToken?: string) =>
    client.request<T>({
      timeout: timeoutOf(config.data),
      ...config,
      headers: {
        ...config.headers,
        "Accept-Language": interfaceLanguage,
        ...(accessToken ? { Authorization: `Bearer ${accessToken}` } : {}),
      },
    });
  const login = useSession.getState();
  try {
    return await send(login.tokens?.accessToken);
  } catch (error) {
    if (!(error instanceof AxiosError) || error.response?.status !== 401 || !login.tokens) {
      throw await readProblem(error);
    }
    const renewed = await refreshTokens(login);
    if (!renewed) {
      throw await readProblem(error);
    }
    return await send(renewed.accessToken).catch(async (failure: unknown) => {
      throw await readProblem(failure);
    });
  }
}

export default apiRequest;
