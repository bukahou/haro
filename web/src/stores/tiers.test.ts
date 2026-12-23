import assert from "node:assert/strict";
import type { ServerResponse } from "node:http";
import { after, beforeEach, test } from "node:test";

import type { Conversation, Turn } from "@/api/generated/model";

import { openBrowser } from "../testing/browser.ts";

const browser = await openBrowser();
const { useSession } = await import("../auth/session.ts");
const { useChat } = await import("./chat.ts");
const { useConversations } = await import("./conversations.ts");
const { dailyRetry } = await import("./liveTurn.ts");
const { canAskDaily, choiceOf, knownTier, useTiers } = await import("./tiers.ts");
after(() => browser.close());

// 隔一会儿才做的（再读标题、断了以后去看）这里都不用等
const realSetTimeout = globalThis.setTimeout;
globalThis.setTimeout = ((run: () => void, millis = 0, ...parameters: unknown[]) =>
  millis < 1000 || parameters.length ? realSetTimeout(run, millis, ...(parameters as [])) : undefined) as unknown as typeof setTimeout;

const said = "这道题怎么证";
let conversationId = "";
let bodies: Record<string, unknown>[] = []; // 发出去的请求体
let stored: Turn[] = [];
let onPost: (response: ServerResponse) => void;

const json = (response: ServerResponse, body: unknown, status = 200) => void response.writeHead(status, { "Content-Type": "application/json" }).end(JSON.stringify(body));
const refuse = (code: string, status = 409) => (response: ServerResponse) => json(response, { code, title: "x", status, detail: "难题这个月到上限了" }, status);
const stream = (response: ServerResponse, ...events: object[]) => {
  response.writeHead(200, { "Content-Type": "text/event-stream" });
  for (const event of [{ type: "started", turn_id: "t1" }, ...events]) response.write(`data: ${JSON.stringify(event)}\n\n`);
};
const store = (more: Partial<Turn> = {}) => (stored = [{ seq: 1, at: null, said, reply: [{ type: "text", text: "答" }], ...more }]);

beforeEach(() => {
  [conversationId, bodies, stored] = [crypto.randomUUID(), [], []];
  useSession.getState().signIn({ accessToken: "a", refreshToken: "r" });
  onPost = (response) => {
    store();
    stream(response, { type: "done", status: "completed" });
    response.end();
  };
  browser.serve((request, body, response) => {
    const path = new URL(request.url ?? "", "http://x").pathname;
    if (request.method === "POST") {
      bodies.push(JSON.parse(body));
      return onPost(response);
    }
    json(response, path.endsWith("/turns") ? { turns: stored, answering: false, next_before: null, next_after: null } : []);
  });
});

const chat = () => useChat.getState();
const thread = () => chat().threads[conversationId];

test("换这条对话的：在列表里留在原来的位置；换不成的原样、抛错", async () => {
  const conversation = (id: string, tier: string) => ({ conversation_id: id, kind: "chat", incognito: false, title: id, tier }) as unknown as Conversation;
  useConversations.setState({ list: [conversation("a", "daily"), conversation("b", "daily")] });
  const asked: string[] = [];
  let works = true;
  browser.serve((request, body, response) => {
    asked.push(`${request.method} ${request.url} ${body}`);
    if (works) json(response, conversation("b", "hard"));
    else refuse("hard_unavailable")(response);
  });
  await useConversations.getState().changeTier("b", "hard");
  works = false;
  await assert.rejects(useConversations.getState().changeTier("a", "hard"));
  assert.deepEqual(useConversations.getState().list?.map((item) => [item.conversation_id, item.tier]), [["a", "daily"], ["b", "hard"]]);
  assert.equal(asked[0], 'PATCH /api/v1/conversations/b {"tier":"hard"}');
});

test("只有这一句用难题：这一句带上，下一句不带；没选的不带", async () => {
  chat().pickNextTier(conversationId, "hard");
  await chat().send(conversationId, said, null, { tier: thread().nextTier });
  assert.equal(thread().nextTier, null);
  await chat().send(conversationId, said, null, { tier: thread().nextTier });
  assert.deepEqual(bodies, [{ text: said, attachment: null, tier: "hard" }, { text: said, attachment: null }]);
});

for (const [code, status] of [["hard_budget_reached", 409], ["monthly_budget_reached", 409], ["hard_unavailable", 409], ["forbidden", 403]] as const) {
  test(`难题不给用（${code}）：这一句连同接着的调查、选的那一档放回去，不自己换；换成日常再发才带 daily`, async () => {
    const research = { task_id: 7, question: "哪个好" };
    onPost = refuse(code, status);
    await chat().send(conversationId, said, null, { research, tier: "hard" });
    assert.deepEqual([thread().returned, thread().live, thread().following, thread().nextTier], [{ text: said, image: null, message: "难题这个月到上限了", code }, null, research, "hard"]);
    assert.equal(bodies.length, 1);
    onPost = (response) => (store(), stream(response, { type: "done", status: "completed" }));
    await chat().send(conversationId, said, null, { research, tier: "daily" });
    assert.deepEqual([bodies[1].tier, bodies[1].research_task_id, thread().returned, thread().live, thread().turns.length], ["daily", 7, null, null, 1]);
  });
}

test("别的原因没发出去的照旧：留在画面上给重发", async () => {
  onPost = refuse("conflict");
  await chat().send(conversationId, said, null, { tier: "hard" });
  assert.deepEqual([thread().returned, thread().live?.notSent], [null, true]);
  onPost = (response) => (store(), stream(response, { type: "done", status: "completed" }));
  await chat().retry(conversationId);
  assert.equal(bodies[1].tier, "hard"); // 重发的那句还是难题
});

test("收起说明：放回输入框的那一句不再提", async () => {
  onPost = refuse("hard_budget_reached");
  await chat().send(conversationId, said, null, { tier: "hard" });
  chat().dismissReturned(conversationId);
  assert.equal(thread().returned, null);
});

test("正在想：记着想了多久、什么时候收到的；来了新的换成新的，来了别的事件、断了就没有了", async () => {
  let open: ServerResponse | undefined;
  onPost = (response) => stream((open = response), { type: "thinking", label: "正在想", elapsed_seconds: 0 });
  const write = async (event: object) => {
    open?.write(`data: ${JSON.stringify(event)}\n\n`);
    await new Promise((resolve) => setTimeout(resolve, 30));
  };
  const ended = chat().send(conversationId, said, null);
  while (!thread()?.live?.thinking) await new Promise((resolve) => setTimeout(resolve, 5));
  const started = Date.now();
  await write({ type: "thinking", label: "正在想", elapsed_seconds: 5 });
  const span = thread().live?.thinking;
  assert.deepEqual([span?.label, span?.seconds, (span?.at ?? 0) >= started, thread().live?.blocks], ["正在想", 5, true, []]);
  await write({ type: "text", text: "先看" });
  assert.equal(thread().live?.thinking, null);
  await write({ type: "thinking", label: "正在想", elapsed_seconds: 0 });
  assert.equal(thread().live?.thinking?.seconds, 0);
  open?.destroy();
  await ended;
  assert.deepEqual([thread().live?.thinking, thread().live?.failure?.kind], [null, "cut"]);
});

for (const code of ["thinking_timeout", "hard_budget_reached"]) {
  test(`答到一半停了（${code}）：说明留着，能改用日常重新回答那一轮，不自己换`, async () => {
    onPost = (response) => (store({ ending: "failed" }), stream(response, { type: "failed", code, message: "想了 5 分钟还没开始回答" }));
    await chat().send(conversationId, said, null, { tier: "hard" });
    assert.deepEqual([thread().returned, thread().live?.failure, dailyRetry(thread().live), bodies.length], [null, { kind: "problem", message: "想了 5 分钟还没开始回答", code }, 1, 1]);
    onPost = (response) => (store({ versions: 1 }), stream(response, { type: "done", status: "completed", turn_changed: true }));
    await chat().revise(conversationId, { kind: "regenerate", seq: 1, tier: "daily" });
    assert.deepEqual([bodies[1], thread().live], [{ tier: "daily" }, null]);
  });
}

test("重新回答不写哪一档的，请求体是空的；难题不给用时原来的还在，能改用日常；接着写不能", async () => {
  store();
  await chat().load(conversationId);
  onPost = refuse("hard_budget_reached");
  await chat().revise(conversationId, { kind: "regenerate", seq: 1 });
  assert.deepEqual([bodies[0], thread().turns.length, dailyRetry(thread().live)], [{}, 1, 1]);
  await chat().revise(conversationId, { kind: "continue", seq: 1 });
  assert.equal(dailyRetry(thread().live), null);
});

test("能选哪几档：读到的留着，没读到的照上次的；不认识的一档当成日常", async () => {
  const daily = { tier: "daily", label: "日常", description: "快", available: true, reason: null, switch_note: null };
  const asked: string[] = [];
  browser.serve((request, _body, response) => {
    if (request.url?.includes("answer-tiers")) asked.push(request.url); // 上一个测试答完后还会读一次列表
    json(response, { current: "daily", can_change: true, choices: [daily] });
  });
  await useTiers.getState().load();
  assert.equal((await useTiers.getState().readFor("c1")).choices.length, 1);
  assert.deepEqual(asked, ["/api/v1/answer-tiers", "/api/v1/answer-tiers?conversation_id=c1"]);
  browser.serve((_request, _body, response) => void response.destroy());
  await useTiers.getState().load();
  assert.equal(choiceOf(useTiers.getState().choices, "daily")?.label, "日常");
  assert.deepEqual([knownTier("hard"), knownTier("以后加的"), knownTier(null)], ["hard", "daily", "daily"]);
  assert.deepEqual([canAskDaily("hard_budget_reached"), canAskDaily("generation_failed"), canAskDaily(null)], [true, false, false]);
});
