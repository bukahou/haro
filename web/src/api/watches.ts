// 盯一件、改盯什么：服务端当场去看一次，最多一分钟，比平常的请求等得久；半路停下（signal）的话它也不看了、什么都不建。
// 生成的函数不能给时限、不能半路停，所以这里自己写请求，类型照契约。
import type { Watch, WatchInput, WatchPatch } from "./generated/model";
import { apiRequest } from "./request";

const lookMillis = 90_000;

const send = (method: "POST" | "PATCH", url: string, data: WatchInput | WatchPatch, signal: AbortSignal) =>
  apiRequest<Watch>({ url, method, headers: { "Content-Type": "application/json" }, data, signal, timeout: lookMillis });

export const createWatchLooking = (input: WatchInput, signal: AbortSignal) => send("POST", "/api/v1/watches", input, signal);
export const updateWatchLooking = (watchId: number, patch: WatchPatch, signal: AbortSignal) => send("PATCH", `/api/v1/watches/${watchId}`, patch, signal);
