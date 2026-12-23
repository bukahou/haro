// 收一轮回答的事件流：说一句（POST /conversations/{id}/messages）、点确认卡片（POST …/confirmations/{actionId}）、
// 重新回答和接着写最后一轮（POST …/turns/{seq}/regenerate、…/continue），响应都是 text/event-stream。浏览器的 EventSource 不能 POST、不能带令牌，所以用 fetch 读响应体，交给 eventsource-parser
// 切成事件。令牌和刷新与别的接口同一套（request.ts）。
//
// 约定（契约 ChatEvent）：started → 按发生的顺序若干 thinking / text / tool_started / tool_finished / research / confirmation / change → sources → done 或 failed。
// 流没以 done / failed 收尾 = 失败（连接断了），由调用方当出错处理（服务端照样会答完、存好，重新读这条对话就能看到）。
import { createParser } from "eventsource-parser";

import { useSession } from "@/auth/session";

import { streamBlocks } from "./blocks";
import { apiBaseURL } from "./config";
import type { AnswerTier, ChatEvent, ConfirmationDecision, MessageSend, Problem, RegenerateTurn } from "./generated/model";
import { ProblemError } from "./problem";
import { interfaceLanguage, refreshTokens } from "./request";

// StreamCutError 是连接断在半路：说的话服务端可能已经收到了（收到过 started 就是收到了），也可能没有。
export class StreamCutError extends Error {}

type StreamBody = MessageSend | ConfirmationDecision | RegenerateTurn;

async function post(path: string, body: StreamBody, accessToken: string | undefined, signal: AbortSignal | undefined) {
  try {
    return await fetch(`${apiBaseURL}${path}`, {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        Accept: "text/event-stream",
        "Accept-Language": interfaceLanguage,
        ...(accessToken ? { Authorization: `Bearer ${accessToken}` } : {}),
      },
      body: JSON.stringify(body),
      signal,
    });
  } catch (failure) {
    throw new StreamCutError("no response", { cause: failure });
  }
}

async function problemFrom(response: Response): Promise<ProblemError | StreamCutError> {
  try {
    return new ProblemError((await response.json()) as Problem);
  } catch {
    // 不是 problem 的回应（网关回的页面之类）：没有说明可给，用状态码
    if (response.status >= 502) return new StreamCutError(`gateway ${response.status}`); // 网关没等到服务端的回答，不等于服务端没收到
    return new ProblemError({ type: "about:blank", code: "internal", title: response.statusText || String(response.status), status: response.status });
  }
}

const conversationPath = (conversationId: string) => `/api/v1/conversations/${encodeURIComponent(conversationId)}`;

const blocksQuery = `?${new URLSearchParams(streamBlocks.map((block) => ["blocks", block])).toString()}`;

// sendMessageStream 发一句；decideStream 是在确认卡片上点了确认 / 取消。每收到一个事件调一次 onEvent；
// 以 done / failed 收尾时正常返回；服务端说不行抛 ProblemError，连接断了（请求发出去了没有回答也算）抛 StreamCutError。
export function sendMessageStream(conversationId: string, body: MessageSend, onEvent: (event: ChatEvent) => void, signal?: AbortSignal) {
  return readStream(`${conversationPath(conversationId)}/messages${blocksQuery}`, body, onEvent, signal);
}

export function decideStream(conversationId: string, actionId: string, body: ConfirmationDecision, onEvent: (event: ChatEvent) => void, signal?: AbortSignal) {
  return readStream(`${conversationPath(conversationId)}/confirmations/${encodeURIComponent(actionId)}${blocksQuery}`, body, onEvent, signal);
}

// reviseStream 换最后一轮的回答：重新回答（写了 tier 的换那一档来答），或者接着写。
export function reviseStream(conversationId: string, revision: { seq: number; kind: "regenerate" | "continue"; tier?: AnswerTier }, onEvent: (event: ChatEvent) => void, signal?: AbortSignal) {
  return readStream(`${conversationPath(conversationId)}/turns/${revision.seq}/${revision.kind}${blocksQuery}`, revision.tier ? { tier: revision.tier } : {}, onEvent, signal);
}

async function readStream(
  path: string,
  body: StreamBody,
  onEvent: (event: ChatEvent) => void,
  signal?: AbortSignal,
): Promise<void> {
  const login = useSession.getState();
  let response = await post(path, body, login.tokens?.accessToken, signal);
  if (response.status === 401 && login.tokens) {
    const renewed = await refreshTokens(login);
    if (renewed) {
      response = await post(path, body, renewed.accessToken, signal);
    }
  }
  if (!response.ok || !response.body) {
    throw await problemFrom(response);
  }
  let finished = false;
  const parser = createParser({
    onEvent: (message) => {
      const event = JSON.parse(message.data) as ChatEvent;
      if (event.type === "done" || event.type === "failed") finished = true;
      onEvent(event);
    },
  });
  const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
  // done / failed 是最后一个事件：收到就不再读（不等服务端关连接，中间的代理可能还留着它）
  while (!finished) {
    let chunk: ReadableStreamReadResult<string>;
    try {
      chunk = await reader.read();
    } catch (failure) {
      throw new StreamCutError("stream broke while reading", { cause: failure }); // 换网、锁屏、网络断开：各浏览器的写法不一样
    }
    if (chunk.done) break;
    parser.feed(chunk.value);
  }
  if (finished) await reader.cancel().catch(() => undefined);
  if (!finished) {
    throw new StreamCutError("stream ended without done / failed");
  }
}
