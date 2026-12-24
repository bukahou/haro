import assert from "node:assert/strict";
import type { ServerResponse } from "node:http";
import { after, beforeEach, test } from "node:test";

import type { Change, ConfirmationCard, Mail, ReplyBlock, Turn } from "@/api/generated/model";

import { openBrowser } from "../testing/browser.ts";
import { mailOf } from "../testing/mail.ts";
import { outreachOf } from "../testing/outreach.ts";

const browser = await openBrowser();
const { useSession } = await import("../auth/session.ts");
const { useChanges } = await import("./changes.ts");
const { cardKey, mergeTurns, useChat } = await import("./chat.ts");
const { useMails } = await import("./mails.ts");
const { useOutreach } = await import("./outreach.ts");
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
let mail: Mail | null = null; // 单独取的那封邮件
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
    if (pathname.startsWith("/api/v1/mails/")) return json(response, mail);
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
    if (due.length) await new Promise((resolve) => realSetTimeout(resolve, 80)); // 机器忙的时候也要够
  }
}

test("平常：收下、答完，画面上换成服务端存的", async () => {
  onMessage = answer;
  await useChat.getState().send(conversationId, said);
  assert.equal(live(), null);
  assert.equal(turns().length, 1);
});

test("还没说收下就断了，其实收到了：先说正在查、不给重发，答完自己换上", async () => {
  onMessage = cut;
  await useChat.getState().send(conversationId, said);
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
  await useChat.getState().send(conversationId, said);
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
  await useChat.getState().send(conversationId, said);
  await pass(10);
  stored = [turnOf(1, said)];
  await useChat.getState().retry(conversationId);
  assert.equal(live(), null);
  assert.equal(posted, 1);
});

test("还在答的时候点了重发：服务端说上一句还在答，接着等它，不当成没发出去", async () => {
  onMessage = cut;
  await useChat.getState().send(conversationId, said);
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
  await useChat.getState().send(conversationId, said);
  await pass(30);
  assert.deepEqual(shown(), { kind: "unsure", canResend: false });
  offline = false;
  await pass(10);
  assert.deepEqual(shown(), { kind: "unsure", canResend: true });
});

test("服务端明说不收：放回输入框，写明原因，画面上不留那一句", async () => {
  onMessage = busy;
  await useChat.getState().send(conversationId, said);
  assert.equal(live(), null);
  assert.deepEqual(useChat.getState().threads[conversationId].returned, { text: said, message: "上一句还在答", code: "conflict" });
});

test("网关回的错误页：不知道服务端收到没有，先查", async () => {
  onMessage = (response) => void response.writeHead(502, { "Content-Type": "text/html" }).end("<h1>Bad gateway</h1>");
  await useChat.getState().send(conversationId, said);
  assert.deepEqual(shown(), { kind: "unsure", canResend: false });
});

test("收下以后断了：照旧等它答完，不给重发", async () => {
  onMessage = (response) => {
    response.writeHead(200, { "Content-Type": "text/event-stream" });
    response.write(`data: ${JSON.stringify({ type: "started", turn_id: "t1" })}\n\n`);
    setImmediate(() => setImmediate(() => response.destroy()));
  };
  await useChat.getState().send(conversationId, said);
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
  assert.equal(asked[0], "?blocks=change&blocks=change_todo&blocks=change_watch&blocks=change_fixed_cost&blocks=sources&blocks=receipt&blocks=outreach&blocks=memory&blocks=mail&blocks=event_group"); // 要办的、盯着的、固定支出的卡片，出处要另外写明才给
  const before = useChanges.getState().touched;
  let duringStream: string[] = [];
  onMessage = (response) => {
    stored = [turnOf(1, "记一条", [changeBlock("c1", "changed")]), turnOf(2, said, [changeBlock("c2", "current")])];
    const change = { type: "change", change: changeOf("c2", "current") };
    stream(response, [{ type: "tool_started", call_id: "k", label: "改日程" }, change, change, { type: "以后加的事件" }, { type: "done", status: "completed" }]);
  };
  const stop = useChat.subscribe(() => (duringStream = live()?.blocks.map((block) => block.type) ?? duringStream));
  await useChat.getState().send(conversationId, said);
  stop();
  assert.deepEqual(duringStream, ["tool", "change"]);
  assert.deepEqual(sent, ["?blocks=change&blocks=change_todo&blocks=change_watch&blocks=change_fixed_cost&blocks=sources&blocks=receipt&blocks=outreach&blocks=memory&blocks=mail&blocks=event_group&blocks=thinking"]); // 流里另认「正在想」
  assert.ok(useChanges.getState().touched > before); // 开着的日历、账目那几页据此重新读
  assert.equal(live(), null);
  assert.deepEqual(turns().map((turn) => turn.reply[0].change?.change_id), ["c1", "c2"]);
  assert.equal(useChanges.getState().known.c1.change.state, "changed");
});

test("说了「刚才那段别记」：前面几轮也标上；读到记录以后先收起正在答的那份再重新读，同一轮不会摆两份", async () => {
  const remembering = (remember: boolean) => ({ remember, label: remember ? null : "这一轮没记", action_label: remember ? "别记这一轮" : "可以记" });
  await open({ ...turnOf(1, "说漏了嘴"), remembering: remembering(true) });
  onMessage = (response) => {
    stored = [{ ...turnOf(1, "说漏了嘴"), remembering: remembering(false) }, { ...turnOf(2, said), remembering: remembering(false) }];
    stream(response, [{ type: "text", text: "好" }, { type: "done", status: "completed" }]);
  };
  const reads: boolean[] = []; // 每一次读最新的一页时，正在答的那份还在不在
  const stop = useChat.subscribe(() => asked.length > reads.length && reads.push(live() !== null));
  await useChat.getState().send(conversationId, said);
  stop();
  assert.deepEqual(turns().map((turn) => turn.remembering?.remember), [false, false]);
  assert.equal(live(), null);
  assert.equal(reads.at(-1), false);
});

test("邮件的卡片：haro 改出新的一版，还没答完旧的一张就不能点了；答完、说不要了以后，前面几轮的跟着换", async () => {
  const card = (more: object): ReplyBlock => ({ type: "mail", mail: mailOf("m1", more) });
  const cards = () => turns().flatMap((turn) => turn.reply.flatMap((block) => (block.mail ? [`${block.mail.version} ${block.mail.state} ${block.mail.can_send}`] : [])));
  await open(turnOf(1, "写封信", [card({})]), turnOf(2, "别的"));
  assert.equal(useMails.getState().known.m1.mail.version, 1);
  const kept = turns()[1];
  let duringStream: string[] = [];
  const superseded = { state: "superseded", can_send: false };
  onMessage = (response) => {
    stored = [turnOf(1, "写封信", [card(superseded)]), turnOf(2, "别的"), turnOf(3, said, [card({ version: 2, ...superseded }), card({ version: 3 })])];
    stream(response, [{ type: "mail", mail: mailOf("m1", { version: 2 }) }, { type: "mail", mail: mailOf("m1", { version: 3 }) }, { type: "done", status: "completed" }]);
  };
  const before = overviews;
  const stop = useChat.subscribe(() => {
    const now = live();
    if (now?.blocks.length === 2 && turns().length === 2) duringStream = [...cards(), ...now.blocks.map((block) => (block.type === "mail" ? `${block.mail.version} ${block.mail.state} ${block.mail.can_send}` : block.type))];
  });
  await useChat.getState().send(conversationId, said);
  stop();
  assert.deepEqual(duringStream, ["1 superseded false", "2 superseded false", "3 waiting true"]);
  assert.deepEqual(cards(), duringStream);
  assert.equal(turns()[1], kept); // 没有这封邮件的几轮不重画
  await new Promise((resolve) => realSetTimeout(resolve, 20));
  assert.ok(overviews > before); // 「等你处理」多了一件
});

test("说「那封不要了」：那一轮里没有卡片，前面还等着点的那张也重新取，不在最近的一页里也取得到", async () => {
  await open(turnOf(1, "写封信", [{ type: "mail", mail: mailOf("m2") }]), turnOf(2, "别的"));
  onMessage = (response) => {
    mail = mailOf("m2", { state: "discarded" });
    stored = [turnOf(1, "写封信", [{ type: "mail", mail }]), turnOf(2, "别的"), turnOf(3, said)];
    stream(response, [{ type: "done", status: "completed" }]);
  };
  await useChat.getState().send(conversationId, said);
  assert.equal(useMails.getState().known.m2.mail.state, "discarded");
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
  assert.deepEqual([sent, overviews > before], [["?blocks=change&blocks=change_todo&blocks=change_watch&blocks=change_fixed_cost&blocks=sources&blocks=receipt&blocks=outreach&blocks=memory&blocks=mail&blocks=event_group&blocks=thinking"], true]); // 「等你处理」少了一件
  assert.deepEqual(Object.keys(useChat.getState().decided).filter((key) => key.startsWith(conversationId)), [cardKey(conversationId, "act_1")]);
  assert.equal(shownCard()?.state, "confirmed");
  assert.equal(live(), null);
  assert.deepEqual(turns().map((turn) => turn.seq), [1, 2, 3, 4]);
});

test("回答里出了要确认的卡片：侧栏上「等你处理」的数重新读；平常的一轮不读", async () => {
  onMessage = answer;
  await useChat.getState().send(conversationId, said);
  await new Promise((resolve) => realSetTimeout(resolve, 20));
  assert.equal(overviews, 0);
  onMessage = (response) => {
    stored = [...stored, turnOf(2, said, [cardBlock("open")])];
    stream(response, [{ type: "confirmation", confirmation: cardOf("open") }, { type: "done", status: "completed" }]);
  };
  await useChat.getState().send(conversationId, said);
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
  assert.deepEqual(live()?.failure, { kind: "problem", message: "上一句还在答", code: "conflict" });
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
  await useChat.getState().send(conversationId, said);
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
  await useChat.getState().send(conversationId, said);
  assert.equal(live(), null);
  onMessage = (response) => {
    stored = [...stored, { ...turnOf(2, said), ending: "failed", ending_note: "出错了，没有答完" }];
    stream(response, [{ type: "failed", code: "以后加的错误码", message: "模型拒绝了" }]);
  };
  await useChat.getState().send(conversationId, said);
  assert.deepEqual([live()?.failure, live()?.storedSeq], [{ kind: "problem", message: "模型拒绝了", code: "以后加的错误码" }, 2]);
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

// ---------- 换最后一轮的回答：重新回答、接着写 ----------

const { answerMark, canRevise, draftOf } = await import("./liveTurn.ts");
const offered = { available: true, reason: null };
const firstAnswer = (more: Partial<Turn> = {}): Turn => ({ ...turnOf(1, said, [{ type: "text", text: "原来的" }]), versions: 0, answered_at: null, regenerate: offered, continue_writing: null, ...more });
const newAnswer = (text = "新的") => firstAnswer({ reply: [{ type: "text", text }], versions: 1, answered_at: "2026-12-23T01:00:00Z" });
const replies = () => turns().map((turn) => turn.reply.map((block) => block.text).join(""));
const regenerate = () => useChat.getState().revise(conversationId, { kind: "regenerate", seq: 1 });
const draftText = () => draftOf(live())?.map((block) => (block.type === "text" ? block.text : block.type)).join("|") ?? null;
// 开着流不收尾，交回接着写事件、收尾、断开的办法
const openStream = (response: ServerResponse, accept = true) => {
  response.writeHead(200, { "Content-Type": "text/event-stream" });
  const write = (event: object) => void response.write(`data: ${JSON.stringify(event)}\n\n`);
  if (accept) write({ type: "started", turn_id: "t1" });
  else response.flushHeaders();
  return { write, cut: () => response.destroy() };
};
const soon = () => new Promise((resolve) => realSetTimeout(resolve, 80)); // 机器忙的时候也要够

test("重新回答：服务端收下以后才拿掉原来的，新的慢慢出来，答完换上，不多一轮；连点只发一次", async () => {
  await open(firstAnswer());
  let stream: ReturnType<typeof openStream> | undefined;
  let path = "";
  onMessage = (response, to) => {
    path = to;
    stream = openStream(response, false);
  };
  const [first, second] = [regenerate(), regenerate()];
  await soon();
  assert.equal(posted, 1);
  assert.deepEqual([live()?.answering, draftText(), canRevise(live())], [true, null, false]); // 还没收下：画的是原来的
  stream?.write({ type: "started", turn_id: "t1" });
  await soon();
  assert.equal(draftText(), ""); // 收下了：原来的拿掉，「haro 在想」
  stream?.write({ type: "tool_started", call_id: "k", label: "在搜索" });
  stream?.write({ type: "text", text: "新" });
  await soon();
  assert.equal(draftText(), "tool|新");
  stored = [newAnswer()];
  stream?.write({ type: "done", status: "completed", turn_changed: true });
  assert.deepEqual(await Promise.all([first, second]), [false, false]);
  assert.deepEqual([posted, path, sent[0]], [1, `/api/v1/conversations/${conversationId}/turns/1/regenerate`, "?blocks=change&blocks=change_todo&blocks=change_watch&blocks=change_fixed_cost&blocks=sources&blocks=receipt&blocks=outreach&blocks=memory&blocks=mail&blocks=event_group&blocks=thinking"]);
  assert.deepEqual([live(), replies()], [null, ["新的"]]);
});

test("重新回答时停下：新写的半截不要，马上画回原来的，不写出错", async () => {
  await open(firstAnswer());
  const paths: string[] = [];
  let stream: ReturnType<typeof openStream> | undefined;
  onMessage = (response, path) => {
    paths.push(path.split("/").slice(-2).join("/"));
    if (path.endsWith("/stop")) {
      response.writeHead(204).end();
      stream?.write({ type: "done", status: "cancelled", turn_changed: false });
      return;
    }
    stream = openStream(response, false);
    realSetTimeout(() => stream?.write({ type: "started", turn_id: "t1" }), 20);
  };
  const ended = regenerate();
  await useChat.getState().stop(conversationId); // 服务端还没说收下就按了停止：等能停时马上停
  assert.equal(await ended, true); // 交给画面说一句「还是原来的回答」
  assert.deepEqual([paths, live(), replies()], [["1/regenerate", "t1/stop"], null, ["原来的"]]);
});

test("没答成：写服务端的原因，画的是原来的；可以再点", async () => {
  await open(firstAnswer());
  onMessage = (response) => stream(response, [{ type: "text", text: "半截" }, { type: "failed", code: "generation_failed", message: "没答成，原来的回答还在", turn_changed: false }]);
  await regenerate();
  assert.deepEqual([live()?.failure, live()?.storedSeq, draftText(), canRevise(live())], [{ kind: "problem", message: "没答成，原来的回答还在", code: "generation_failed" }, 1, null, true]);
  onMessage = (response) => {
    stored = [newAnswer()];
    stream(response, [{ type: "done", status: "completed", turn_changed: true }]);
  };
  await regenerate();
  assert.deepEqual([live(), replies()], [null, ["新的"]]);
});

test("两个标签页：这边说正在答，写原因；那边换好了，这边跟着变，说明收起来", async () => {
  await open(firstAnswer());
  onMessage = busy;
  await regenerate();
  assert.deepEqual([live()?.failure, live()?.turnId, draftText()], [{ kind: "problem", message: "上一句还在答", code: "conflict" }, null, null]);
  await useChat.getState().catchUp(conversationId); // 还没换好：说明留着
  assert.notEqual(live(), null);
  stored = [newAnswer()];
  await useChat.getState().catchUp(conversationId);
  assert.deepEqual([live(), replies()], [null, ["新的"]]);
});

test("重新回答到一半断了：那边还在写就等着，写好了换上；没写成的说原来的还在", async () => {
  for (const [after, texts, failure] of [[newAnswer(), ["新的"], undefined], [firstAnswer(), ["原来的"], "kept"]] as const) {
    answering = false;
    await open(firstAnswer());
    answering = true;
    onMessage = (response) => {
      const stream = openStream(response);
      stream.write({ type: "text", text: "新" });
      realSetTimeout(stream.cut, 20);
    };
    await regenerate();
    await pass(10);
    assert.deepEqual([live()?.failure?.kind, draftText(), canRevise(live())], ["cut", "新", false]);
    [answering, stored] = [false, [after]];
    await pass(5);
    assert.deepEqual([live()?.failure?.kind, draftText(), replies()], [failure, null, texts]);
    useChat.getState().dismiss(conversationId);
    conversationId = crypto.randomUUID();
  }
});

test("点了以后没收到回答：查过两次没换才说还是原来的；没网时不算查过", async () => {
  await open(firstAnswer());
  onMessage = cut;
  offline = true;
  await regenerate();
  await pass(20);
  assert.deepEqual([live()?.failure?.kind, canRevise(live()), draftText()], ["unsure", false, null]);
  offline = false;
  await pass(10);
  assert.deepEqual([live()?.failure?.kind, live()?.storedSeq, canRevise(live()), posted], ["kept", 1, true, 1]);
  const requests = asked.length;
  await pass(20);
  assert.equal(asked.length, requests); // 查清了，不再查
  await regenerate();
  stored = [newAnswer()]; // 其实收到了
  await pass(5);
  assert.deepEqual([live(), replies()], [null, ["新的"]]);
});

test("答完了、只是读记录那一下没网：写好的留在画面上，读到了再换上，不出两份", async () => {
  await open(firstAnswer());
  onMessage = (response) => {
    [stored, offline] = [[newAnswer()], true];
    stream(response, [{ type: "text", text: "新的" }, { type: "done", status: "completed", turn_changed: true }]);
  };
  await regenerate();
  assert.deepEqual([draftText(), replies(), canRevise(live())], ["新的", ["原来的"], false]);
  offline = false;
  await pass(5);
  assert.deepEqual([live(), replies()], [null, ["新的"]]);
});

test("说一句也一样：答完了、读记录那一下没网，读到了再换上，不出两份", async () => {
  onMessage = (response) => {
    offline = true;
    answer(response);
  };
  await useChat.getState().send(conversationId, said);
  assert.equal(live()?.blocks.length, 1);
  offline = false;
  await pass(5);
  assert.deepEqual([live(), turns().length], [null, 1]);
});

test("正在重新回答时家里又说了一句：原来的还在，后面多一轮；再也不能换", async () => {
  await open(firstAnswer());
  onMessage = (response) => {
    stored = [firstAnswer({ regenerate: null }), turnOf(2, "家里说的")];
    answering = true; // 家里那一句正在答：不影响这边收尾
    stream(response, [{ type: "failed", code: "generation_failed", message: "后面又说过话了", turn_changed: false }]);
  };
  await regenerate();
  assert.deepEqual([live()?.failure, turns().map((turn) => turn.seq), turns()[0].regenerate], [{ kind: "problem", message: "后面又说过话了", code: "generation_failed" }, [1, 2], null]);
});

test("接着写：又到上限的还能再接；一次一段都算同一轮", async () => {
  const half = (text: string, times: number) => firstAnswer({ reply: [{ type: "text", text: `${text}（没说完）`, tail_note: "（没说完）" }], ending: "incomplete", continue_writing: offered, answered_at: times ? `2026-12-23T0${times}:00:00Z` : null });
  await open(half("一", 0));
  const go = () => useChat.getState().revise(conversationId, { kind: "continue", seq: 1 });
  onMessage = (response, path) => {
    assert.ok(path.endsWith("/turns/1/continue"));
    stored = [half("一二", 1)];
    stream(response, [{ type: "text", text: "二" }, { type: "done", status: "incomplete", turn_changed: true }]);
  };
  await go();
  assert.deepEqual([live(), replies(), turns()[0].continue_writing], [null, ["一二（没说完）"], offered]);
  onMessage = (response) => {
    stored = [half("一二三", 2)];
    stream(response, [{ type: "text", text: "三" }, { type: "failed", code: "generation_failed", message: "写到一半出错了：写出来的留着", turn_changed: true }]);
  };
  await go();
  assert.deepEqual([live()?.failure?.kind, live()?.turnChanged, replies()], ["problem", true, ["一二三（没说完）"]]);
});

test("先发出去的那次读后到：不把换好的回答盖回旧的", async () => {
  await open(firstAnswer());
  let late: ServerResponse | undefined;
  browser.serve((_request, _body, response) => void (late = response));
  const slow = useChat.getState().catchUp(conversationId);
  await soon();
  browser.serve((_request, _body, response) => json(response, { turns: [newAnswer()], answering: false, next_before: null, next_after: null }));
  await useChat.getState().catchUp(conversationId);
  json(late!, { turns: [firstAnswer()], answering: true, next_before: null, next_after: null });
  await slow;
  assert.deepEqual([replies(), useChat.getState().threads[conversationId].answering], [["新的"], false]);
});

test("有一句不知道发没发出去时不给重新回答：点了会把那句丢掉；少了这些字段的旧服务端照样认", async () => {
  await open(turnOf(1, "以前的"));
  onMessage = cut;
  await useChat.getState().send(conversationId, said);
  assert.equal(canRevise(live()), false);
  assert.equal(canRevise(null), true);
  assert.equal(answerMark(turnOf(1, "x")), "/0");
});

test("带着一条日程问：写上是哪一条、哪一次，名字不发；没发出去、重发的那句也带着；下一句不带", async () => {
  const bodies: unknown[] = [];
  const asked = { kind: "event", id: "ev1", occurrence_start: "2026-12-31T01:00:00Z" };
  const about = { ...asked, label: "例会" };
  await open(turnOf(1, "在吗"));
  onMessage = busy;
  browser.serve((request, body, response) => {
    if (request.method !== "POST") return json(response, { turns: stored, answering: false, next_before: null, next_after: null });
    bodies.push(JSON.parse(body));
    onMessage(response, "");
  });
  await useChat.getState().send(conversationId, said, { about });
  onMessage = answer;
  await useChat.getState().send(conversationId, said, { about: useChat.getState().threads[conversationId].about }); // 带着的那一条也放回输入框上面
  await useChat.getState().send(conversationId, said);
  assert.deepEqual(bodies, [{ text: said, about: asked }, { text: said, about: asked }, { text: said }]);
});

// ---------- 从「找你的」点进来：翻到以前的一轮 ----------

const state = () => useChat.getState().threads[conversationId];
const seqs = () => turns().map((turn) => turn.seq);

test("翻到以前的一轮：最新的一页里有的照平常；隔得远的只读那一段，不把中间的都读下来；重新读也还是那一段", async () => {
  stored = Array.from({ length: 30 }, (_, index) => turnOf(index + 1, `第 ${index + 1} 句`));
  await useChat.getState().openAt(conversationId, 29);
  assert.deepEqual([seqs(), state().aside, asked.length], [[29, 30], false, 1]);
  stored[3] = turnOf(4, "第 4 句", [{ type: "outreach", outreach: outreachOf("o4") }, { type: "text", text: "该吃药了" }]);
  stored = stored.filter((turn) => turn.seq < 5 || turn.seq > 20); // 一页只有两轮：让第 4 轮落在那一页里
  await useChat.getState().openAt(conversationId, 4);
  assert.deepEqual([seqs(), state().aside, state().nextBefore], [[3, 4], true, 3]);
  assert.equal(useOutreach.getState().known.o4.outreach.outreach_id, "o4"); // 「找你的」那一页看的是同一份
  await useChat.getState().reread(conversationId);
  await useChat.getState().loadOlder(conversationId);
  assert.deepEqual([seqs(), state().aside], [[1, 2, 3, 4], true]);
  await useChat.getState().load(conversationId);
  assert.deepEqual([seqs(), state().aside], [[29, 30], false]);
});

test("停在以前的一段时说一句：先回到最新的，回答接在那里；要找的那一轮没有了，停在最新的", async () => {
  stored = [1, 2, 3, 40, 41, 42].map((seq) => turnOf(seq, `第 ${seq} 句`));
  await useChat.getState().openAt(conversationId, 3);
  assert.deepEqual([seqs(), state().aside], [[2, 3], true]);
  onMessage = (response) => {
    stored.push(turnOf(43, said));
    stream(response, [{ type: "text", text: "记好了" }, { type: "done", status: "completed" }]);
  };
  await useChat.getState().send(conversationId, said);
  assert.deepEqual([seqs(), state().aside, live()], [[41, 42, 43], false, null]);
  await useChat.getState().openAt(conversationId, 20);
  assert.deepEqual([seqs(), state().aside], [[42, 43], false]);
});
