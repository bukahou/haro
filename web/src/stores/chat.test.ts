import assert from "node:assert/strict";
import type { ServerResponse } from "node:http";
import { after, beforeEach, test } from "node:test";

import { openBrowser } from "../testing/browser.ts";

const browser = await openBrowser();
const { useSession } = await import("../auth/session.ts");
const { useChat } = await import("./chat.ts");
after(() => browser.close());

const said = "记一笔 500";
const turnOf = (seq: number, text: string) => ({ seq, at: "2026-12-23T00:00:00Z", said: text, reply: [{ type: "text", text: "记好了" }] });

let conversationId = "";
let posted = 0; // 说这一句的请求到了服务端几次
let stored: unknown[] = []; // 服务端存着的几轮
let offline = false; // 没网：什么都读不到
let onMessage: (response: ServerResponse) => void;

const cut = (response: ServerResponse) => void response.destroy();
const answer = (response: ServerResponse) => {
  response.writeHead(200, { "Content-Type": "text/event-stream" });
  for (const event of [{ type: "started", turn_id: "t1" }, { type: "text", text: "记好了" }, { type: "done", status: "completed" }]) {
    response.write(`data: ${JSON.stringify(event)}\n\n`);
  }
  stored.push(turnOf(stored.length + 1, said));
  response.end();
};
const busy = (response: ServerResponse) =>
  void response.writeHead(409, { "Content-Type": "application/problem+json" }).end(JSON.stringify({ code: "conflict", title: "Conflict", status: 409, detail: "上一句还在答" }));

// 假的钟：一秒以上的 setTimeout（隔一会儿看一次这类）由 pass 拨着走；短的、fetch 自己的超时（带着参数的）照常
const realSetTimeout = globalThis.setTimeout;
let clock = 0;
let waiting: { at: number; run: () => void }[] = [];
globalThis.setTimeout = ((run: () => void, millis = 0, ...parameters: unknown[]) => {
  if (millis < 1000 || parameters.length) return realSetTimeout(run, millis, ...(parameters as []));
  waiting.push({ at: clock + millis, run });
  return undefined;
}) as unknown as typeof setTimeout;

beforeEach(() => {
  [clock, waiting] = [0, []];
  conversationId = crypto.randomUUID();
  [posted, stored, offline] = [0, [], false];
  useSession.getState().signIn({ accessToken: "a", refreshToken: "r" });
  browser.serve((request, _body, response) => {
    const json = (body: unknown) => void response.writeHead(200, { "Content-Type": "application/json" }).end(JSON.stringify(body));
    if (request.method === "POST") {
      posted++;
      return onMessage(response);
    }
    if (offline) return cut(response);
    return request.url?.includes("/turns") ? json({ turns: stored, next_before: null, next_after: null }) : json([]);
  });
});

const live = () => useChat.getState().threads[conversationId]?.live ?? null;
const turns = () => useChat.getState().threads[conversationId]?.turns ?? [];
const shown = () => ({ kind: live()?.failure?.kind, canResend: live()?.notSent });

// 过 seconds 秒，一秒一秒拨；每拨到一个到点的，等它发出去的请求都有结果（本机的来回几毫秒）
async function pass(seconds: number) {
  for (const end = clock + seconds * 1000; clock < end; ) {
    clock += 1000;
    const due = waiting.filter((timer) => timer.at <= clock);
    waiting = waiting.filter((timer) => timer.at > clock);
    due.forEach((timer) => timer.run());
    if (due.length) await new Promise((resolve) => realSetTimeout(resolve, 30));
  }
}

test("平常：收下、答完，画面上换成服务端存的", async () => {
  onMessage = answer;
  await useChat.getState().send(conversationId, said, null);
  assert.equal(live(), null);
  assert.equal(turns().length, 1);
});

test("还没说收下就断了，其实收到了：先说正在查、不给重发，答完自己换上", async () => {
  onMessage = cut;
  await useChat.getState().send(conversationId, said, null);
  assert.deepEqual(shown(), { kind: "unsure", canResend: false });
  await pass(5);
  assert.deepEqual(shown(), { kind: "unsure", canResend: false });
  stored = [turnOf(1, said)]; // 服务端答完、存好了
  await pass(5);
  assert.equal(live(), null);
  assert.equal(turns().length, 1);
  assert.equal(posted, 1);
});

test("还没说收下就断了，真没收到：查过两次都没有才给重发，重发一次就答", async () => {
  onMessage = cut;
  await useChat.getState().send(conversationId, said, null);
  await pass(10);
  assert.deepEqual(shown(), { kind: "unsure", canResend: true });
  onMessage = answer;
  await useChat.getState().retry(conversationId);
  assert.equal(live(), null);
  assert.equal(posted, 2);
  assert.equal(stored.length, 1);
});

test("答得慢，给了重发以后才存好：点重发先再查一遍，不再发", async () => {
  onMessage = cut;
  await useChat.getState().send(conversationId, said, null);
  await pass(10);
  stored = [turnOf(1, said)];
  await useChat.getState().retry(conversationId);
  assert.equal(live(), null);
  assert.equal(posted, 1);
});

test("还在答的时候点了重发：服务端说上一句还在答，接着等它，不当成没发出去", async () => {
  onMessage = cut;
  await useChat.getState().send(conversationId, said, null);
  await pass(10);
  onMessage = busy;
  await useChat.getState().retry(conversationId);
  await pass(5);
  assert.deepEqual(shown(), { kind: "unsure", canResend: false });
  stored = [turnOf(1, said)];
  await pass(5);
  assert.equal(live(), null);
  assert.equal(turns().length, 1);
});

test("没网时查不成，不算查过；有网了再查", async () => {
  onMessage = cut;
  offline = true;
  await useChat.getState().send(conversationId, said, null);
  await pass(30);
  assert.deepEqual(shown(), { kind: "unsure", canResend: false });
  offline = false;
  await pass(10);
  assert.deepEqual(shown(), { kind: "unsure", canResend: true });
});

test("服务端明说不收：马上可以重发", async () => {
  onMessage = busy;
  await useChat.getState().send(conversationId, said, null);
  assert.deepEqual(shown(), { kind: "problem", canResend: true });
});

test("网关回的错误页：不知道服务端收到没有，先查", async () => {
  onMessage = (response) => void response.writeHead(502, { "Content-Type": "text/html" }).end("<h1>Bad gateway</h1>");
  await useChat.getState().send(conversationId, said, null);
  assert.deepEqual(shown(), { kind: "unsure", canResend: false });
});

test("收下以后断了：照旧等它答完，不给重发", async () => {
  onMessage = (response) => {
    response.writeHead(200, { "Content-Type": "text/event-stream" });
    response.write(`data: ${JSON.stringify({ type: "started", turn_id: "t1" })}\n\n`);
    setImmediate(() => setImmediate(() => response.destroy()));
  };
  await useChat.getState().send(conversationId, said, null);
  await pass(15);
  assert.deepEqual(shown(), { kind: "cut", canResend: false });
  stored = [turnOf(1, said)];
  await pass(5);
  assert.equal(live(), null);
});
