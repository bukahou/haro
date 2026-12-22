import assert from "node:assert/strict";
import type { ServerResponse } from "node:http";
import { after, beforeEach, test } from "node:test";

import type { Change, ConfirmationCard, ReplyBlock, Turn } from "@/api/generated/model";

import { openBrowser } from "../testing/browser.ts";

const browser = await openBrowser();
const { useSession } = await import("../auth/session.ts");
const { useChanges } = await import("./changes.ts");
const { cardKey, mergeTurns, useChat } = await import("./chat.ts");
after(() => browser.close());

const said = "记一笔 500";
const turnOf = (seq: number, text: string, reply: ReplyBlock[] = [{ type: "text", text: "记好了" }]): Turn => ({ seq, at: "2026-12-23T00:00:00Z", said: text, reply });

let conversationId = "";
let posted = 0; // 说这一句的请求到了服务端几次
let stored: Turn[] = []; // 服务端存着的几轮
let answering = false; // 服务端说有一轮正在答
let asked: string[] = []; // 读记录的请求带的参数
let offline = false; // 没网：什么都读不到
let sent: string[] = []; // 发出去的请求带的参数
let overviews = 0; // 概览（「等你处理」有几件）读了几次
let onMessage: (response: ServerResponse, path: string) => void;

const cut = (response: ServerResponse) => void response.destroy();
const stream = (response: ServerResponse, events: object[]) => {
  response.writeHead(200, { "Content-Type": "text/event-stream" });
  for (const event of [{ type: "started", turn_id: "t1" }, ...events]) response.write(`data: ${JSON.stringify(event)}\n\n`);
  response.end();
};
const answer = (response: ServerResponse) => {
  stored.push(turnOf(stored.length + 1, said));
  stream(response, [{ type: "text", text: "记好了" }, { type: "done", status: "completed" }]);
};
const json = (response: ServerResponse, body: unknown) => void response.writeHead(200, { "Content-Type": "application/json" }).end(JSON.stringify(body));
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
  [posted, stored, offline, answering, asked] = [0, [], false, false, []];
  useSession.getState().signIn({ accessToken: "a", refreshToken: "r" });
  [sent, overviews] = [[], 0];
  browser.serve((request, _body, response) => {
    const { pathname, search, searchParams: query } = new URL(request.url ?? "", "http://x");
    if (request.method === "POST") {
      posted++;
      sent.push(search);
      return onMessage(response, pathname);
    }
    if (offline) return cut(response);
    if (pathname.endsWith("/me/overview")) overviews++;
    if (!pathname.endsWith("/turns")) return json(response, []);
    asked.push(search);
    // 一页两轮，不带参数是最新的两轮
    const [before, after] = [Number(query.get("before") ?? Infinity), Number(query.get("after") ?? 0)];
    const matched = stored.filter((turn) => turn.seq < before && turn.seq > after);
    const page = query.has("after") ? matched.slice(0, 2) : matched.slice(-2);
    json(response, {
      turns: page, answering, next_before: !query.has("after") && matched.length > 2 ? page[0].seq : null,
      next_after: query.has("after") && matched.length > 2 ? page[1].seq : null,
    });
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

// ---------- 改动的卡片、确认卡片、别处正在答 ----------

const changeOf = (id: string, state: string) => ({ change_id: id, title: "改了日程", state, undo: { available: state === "current" } }) as Change;
const changeBlock = (id: string, state: string): ReplyBlock => ({ type: "change", change: changeOf(id, state) });
const cardOf = (state: string): ConfirmationCard => ({
  action_id: "act_1", label: "删日程", source: "app", state, state_label: state, reason: null, can_retry: state === "expired", items: [], items_note: null,
  expires_at: "2026-12-23T00:10:00Z", open: state === "open",
});
const cardBlock = (state: string): ReplyBlock => ({ type: "confirmation", confirmation: cardOf(state) });
const shownCard = () => turns().flatMap((turn) => turn.reply).find((block) => block.type === "confirmation")?.confirmation;
const open = (...held: Turn[]) => {
  stored = held;
  return useChat.getState().load(conversationId);
};

test("改动的卡片：读记录、收事件流时都有，重复的事件不出两张；答完以后，前面说同一样东西的卡片也换成现在的样子", async () => {
  await open(turnOf(1, "记一条", [changeBlock("c1", "current")]));
  assert.equal(asked[0], "?blocks=change&blocks=change_todo"); // 要办的卡片要另外写明才给
  const before = useChanges.getState().touched;
  let duringStream: string[] = [];
  onMessage = (response) => {
    stored = [turnOf(1, "记一条", [changeBlock("c1", "changed")]), turnOf(2, said, [changeBlock("c2", "current")])];
    const change = { type: "change", change: changeOf("c2", "current") };
    stream(response, [{ type: "tool_started", call_id: "k", label: "改日程" }, change, change, { type: "以后加的事件" }, { type: "done", status: "completed" }]);
  };
  const stop = useChat.subscribe(() => (duringStream = live()?.blocks.map((block) => block.type) ?? duringStream));
  await useChat.getState().send(conversationId, said, null);
  stop();
  assert.deepEqual(duringStream, ["tool", "change"]);
  assert.deepEqual(sent, ["?blocks=change&blocks=change_todo"]);
  assert.ok(useChanges.getState().touched > before); // 开着的日历、账目那几页据此重新读
  assert.equal(live(), null);
  assert.deepEqual(turns().map((turn) => turn.reply[0].change?.change_id), ["c1", "c2"]);
  assert.equal(useChanges.getState().known.c1.change.state, "changed");
});

test("点了确认：那张卡片在往前翻出来的一页里，也重新取", async () => {
  await open(turnOf(1, "删", [cardBlock("open")]), turnOf(2, "别的"), turnOf(3, "别的"));
  await useChat.getState().loadOlder(conversationId);
  assert.deepEqual(turns().map((turn) => turn.seq), [1, 2, 3]);
  onMessage = (response) => {
    stored = [turnOf(1, "删", [cardBlock("confirmed")]), turnOf(2, "别的"), turnOf(3, "别的"), turnOf(4, "确认")];
    stream(response, [{ type: "done", status: "completed" }]);
  };
  const before = overviews;
  await useChat.getState().decide(conversationId, "act_1", true);
  await new Promise((resolve) => realSetTimeout(resolve, 20));
  assert.deepEqual([sent, overviews > before], [["?blocks=change&blocks=change_todo"], true]); // 「等你处理」少了一件
  assert.deepEqual(Object.keys(useChat.getState().decided).filter((key) => key.startsWith(conversationId)), [cardKey(conversationId, "act_1")]);
  assert.equal(shownCard()?.state, "confirmed");
  assert.equal(live(), null);
  assert.deepEqual(turns().map((turn) => turn.seq), [1, 2, 3, 4]);
});

test("回答里出了要确认的卡片：侧栏上「等你处理」的数重新读；平常的一轮不读", async () => {
  onMessage = answer;
  await useChat.getState().send(conversationId, said, null);
  await new Promise((resolve) => realSetTimeout(resolve, 20));
  assert.equal(overviews, 0);
  onMessage = (response) => {
    stored = [...stored, turnOf(2, said, [cardBlock("open")])];
    stream(response, [{ type: "confirmation", confirmation: cardOf("open") }, { type: "done", status: "completed" }]);
  };
  await useChat.getState().send(conversationId, said, null);
  await new Promise((resolve) => realSetTimeout(resolve, 20));
  assert.equal(overviews, 1);
});

test("点确认被拒绝：写服务端的原因，卡片重新取一次", async () => {
  await open(turnOf(1, "删", [cardBlock("open")]));
  onMessage = (response) => {
    stored = [turnOf(1, "删", [cardBlock("expired")])];
    busy(response);
  };
  await useChat.getState().decide(conversationId, "act_1", true);
  assert.deepEqual(live()?.failure, { kind: "problem", message: "上一句还在答" });
  assert.equal(shownCard()?.state, "expired");
});

test("再来一次：同一张卡片重新能点；连点两下只问一次", async () => {
  await open(turnOf(1, "删", [cardBlock("expired")]));
  const elsewhere = cardKey("别的对话", "act_1"); // 编号只在一条对话里不重复：别的对话里的 act_1 不受影响
  useChat.setState({ decided: { [cardKey(conversationId, "act_1")]: true, [elsewhere]: true } });
  onMessage = (response, path) => json(response, path.endsWith("/confirmations/act_1/retry") ? cardOf("open") : null);
  await Promise.all([useChat.getState().reopen(conversationId, "act_1"), useChat.getState().reopen(conversationId, "act_1")]);
  assert.equal(posted, 1);
  assert.equal(shownCard()?.open, true);
  assert.deepEqual([useChat.getState().decided, useChat.getState().cardTroubles, useChat.getState().reopening], [{ [elsewhere]: true }, {}, {}]);
});

test("再来一次没成：409 写原因；没收到回答时，重新取到了才说做成没有", async () => {
  await open(turnOf(1, "删", [cardBlock("expired")]));
  const trouble = () => useChat.getState().cardTroubles[cardKey(conversationId, "act_1")];
  onMessage = busy;
  await useChat.getState().reopen(conversationId, "act_1");
  assert.deepEqual(trouble(), { kind: "problem", message: "上一句还在答" });
  onMessage = cut;
  await useChat.getState().reopen(conversationId, "act_1");
  assert.deepEqual(trouble(), { kind: "notDone" });
  offline = true;
  await useChat.getState().reopen(conversationId, "act_1");
  assert.deepEqual(trouble(), { kind: "unsure" });
  offline = false;
  await useChat.getState().recheckCard(conversationId, "act_1"); // 点了「看看现在怎样」
  assert.deepEqual(trouble(), { kind: "notDone" });
  onMessage = (response) => {
    stored = [turnOf(1, "删", [cardBlock("open")])]; // 其实做成了，只是回答没收到
    cut(response);
  };
  await useChat.getState().reopen(conversationId, "act_1");
  assert.deepEqual([trouble(), shownCard()?.open], [undefined, true]);
});

test("别处正在答：读记录时知道；断了以后服务端说还在答，就不说没收到", async () => {
  await open(turnOf(1, "早上说的"));
  answering = true;
  await useChat.getState().catchUp(conversationId);
  assert.equal(useChat.getState().threads[conversationId].answering, true);
  onMessage = cut;
  await useChat.getState().send(conversationId, said, null);
  await pass(20);
  assert.deepEqual(shown(), { kind: "unsure", canResend: false });
  answering = false;
  stored = [...stored, turnOf(2, said)];
  await pass(5);
  assert.equal(live(), null);
  assert.equal(useChat.getState().threads[conversationId].answering, false);
});

test("停下了：记录里写着没说完的，这边不再写一遍；出错的原因只有这里知道，留着", async () => {
  onMessage = (response) => {
    stored = [{ ...turnOf(1, said), ending: "stopped", ending_note: "停下了，没有说完" }];
    stream(response, [{ type: "done", status: "cancelled" }]);
  };
  await useChat.getState().send(conversationId, said, null);
  assert.equal(live(), null);
  onMessage = (response) => {
    stored = [...stored, { ...turnOf(2, said), ending: "failed", ending_note: "出错了，没有答完" }];
    stream(response, [{ type: "failed", code: "以后加的错误码", message: "模型拒绝了" }]);
  };
  await useChat.getState().send(conversationId, said, null);
  assert.deepEqual([live()?.failure, live()?.storedSeq], [{ kind: "problem", message: "模型拒绝了" }, 2]);
});

test("离开很久再回来，中间隔着没读到的：从最新的一页重来，接着能往前翻", async () => {
  await open(turnOf(1, "一"), turnOf(2, "二"));
  stored = [...stored, ...[3, 4, 5, 6].map((seq) => turnOf(seq, "新的"))];
  await useChat.getState().reread(conversationId);
  assert.deepEqual([turns().map((turn) => turn.seq), useChat.getState().threads[conversationId].nextBefore], [[5, 6], 5]);
});

test("并进新读到的几轮：一样的原样交回（画面不动），更早的不要，不重复", () => {
  const held = [turnOf(2, "二"), turnOf(3, "三")];
  assert.equal(mergeTurns(held, [turnOf(1, "一"), turnOf(3, "三")]), held);
  const merged = mergeTurns(held, [turnOf(3, "三，答完了"), turnOf(4, "四")]);
  assert.deepEqual(merged.map((turn) => turn.said), ["二", "三，答完了", "四"]);
  assert.equal(merged[0], held[0]);
});
