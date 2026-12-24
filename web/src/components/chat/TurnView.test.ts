import assert from "node:assert/strict";
import { after, test } from "node:test";

import type { Change, CitedSource, ConfirmationCard, ReplyBlock, Turn } from "@/api/generated/model";
import type { LiveBlock, LiveTurn } from "@/stores/liveTurn";

import { openBrowser } from "../../testing/browser.ts";
import { outreachOf } from "../../testing/outreach.ts";

const browser = await openBrowser();
const { createElement } = await import("react");
const { render, wordsOf } = await import("../../testing/render.ts");
const { LiveView, TurnView } = await import("./TurnView.tsx");
const { applyEvent } = await import("../../stores/liveTurn.ts");
const { useTiers } = await import("../../stores/tiers.ts");
after(() => browser.close());

const html = (reply: ReplyBlock[], turn: Partial<Turn> = {}, explained = false, live: LiveTurn | null = null, revisable = true) =>
  render(createElement(TurnView, { turn: { seq: 1, at: null, said: "删掉", reply, ...turn }, conversationId: "voice", busy: false, explained, live, revisable }));
const words = (...of: Parameters<typeof html>) => wordsOf(html(...of));

const card: ConfirmationCard = {
  action_id: "act_1", label: "改记下的事", source: "terminal", state: "open", state_label: "等你确认", reason: null, can_retry: false, items_note: null,
  items: [{ label: "爱吃牛肉", detail: "昨天记的", before: null, after: null }, { label: "内容", detail: null, before: "爱吃牛肉", after: "不吃牛肉" }],
  expires_at: "2026-12-23T00:10:00Z", open: true,
};
const confirmation = (more: Partial<ConfirmationCard> = {}): ReplyBlock[] => [{ type: "confirmation", confirmation: { ...card, ...more } }];

test("确认卡片：要动哪一条、旧的 → 新的、谁提的，能确认、取消", () => {
  const shown = words(confirmation());
  for (const part of ["改记下的事 家里说的 等你确认", "爱吃牛肉 昨天记的", "内容 爱吃牛肉 不吃牛肉", "取消 确认", "前没确认就作废"]) assert.ok(shown.includes(part), `没有「${part}」：${shown}`);
});

test("确认卡片处理完了、过期了：没有确认按钮；能再来的给「再来一次」；原因、内容清掉了的说明照写", () => {
  const done = html(confirmation({ open: false, state: "confirmed", state_label: "已确认", reason: "没等到结果", items: [], items_note: "具体内容只留 30 天，已经清掉了" }));
  assert.ok(!done.includes("<button"));
  assert.match(wordsOf(done), /已确认.*30 天.*没等到结果/);
  assert.match(words(confirmation({ open: false, state: "expired", state_label: "过期了，没有做", can_retry: true })), /过期了，没有做.*再来一次/);
});

test("没见过的状态、少了的字段：确认卡片照样显示，不能点的不给按钮", () => {
  assert.match(words(confirmation({ open: false, state: "以后加的", state_label: "转给别人了" })), /改记下的事.*转给别人了/);
  const old = html([{ type: "confirmation", confirmation: { action_id: "act_1", label: "删除日程", expires_at: "2026-12-23T00:10:00Z", open: false } as ConfirmationCard }]);
  assert.match(wordsOf(old), /删除日程 已经处理了/);
  assert.ok(!old.includes("<button"));
});

test("没答完：写说明；系统补的那句不再写一遍，也不给复制；这边已经写着出错的原因就不写", () => {
  const reply: ReplyBlock[] = [{ type: "text", text: "（没有回答）", placeholder: true }];
  const shown = html(reply, { ending: "stopped", ending_note: "停下了，没有说完" });
  assert.equal(wordsOf(shown), "删掉 停下了，没有说完");
  assert.ok(!shown.includes("<button"));
  assert.equal(words(reply, { ending: null, ending_note: null }), "删掉 （没有回答）");
  assert.equal(words([], { ending: "failed", ending_note: "出错了，没有答完" }, true), "删掉");
});

test("「haro 记得的」入口：记录里、正在答的时候都有，点了去那一页", () => {
  const memory = { title: "haro 记得的", detail: "一共 23 条，有 2 条是新记的", unseen: 2 };
  const shown = html([{ type: "memory", memory }, { type: "text", text: "记得这几件" }]);
  assert.match(wordsOf(shown), /haro 记得的 一共 23 条，有 2 条是新记的 记得这几件/);
  assert.ok(shown.includes('href="/me/memory"'));
  assert.deepEqual(applyEvent([], { type: "memory", memory }), [{ type: "memory", memory }]);
});

test("别记这一轮：按钮上的字是服务端给的；标着没记的写明、能改回来；无痕的、haro 自己来说的没有；从记忆页点过来找得到这一轮", () => {
  const remembering = { remember: true, label: null, action_label: "别记这一轮" };
  const reply: ReplyBlock[] = [{ type: "text", text: "好" }];
  const shown = html(reply, { seq: 7, remembering });
  assert.ok(shown.includes('aria-label="别记这一轮"') && shown.includes('id="turn-7"'));
  const skipped = html(reply, { remembering: { remember: false, label: "这一轮没记", action_label: "可以记" } });
  assert.match(wordsOf(skipped), /这一轮没记 可以记/);
  for (const turn of [{ remembering: null }, {}, { said: "", remembering }]) assert.ok(!html(reply, turn).includes("别记这一轮"));
});

test("haro 来找你的那一轮：说的话画在卡片里、只有一遍，从「找你的」点过来找得到这一轮；不写 outreach 的服务端照旧是一段话", () => {
  const reply: ReplyBlock[] = [{ type: "outreach", outreach: outreachOf("o1") }, { type: "text", text: "十点看牙医" }];
  const page = html(reply, { said: "", seq: 7 });
  assert.match(wordsOf(page), /^提醒 新的 .*十点看牙医 看日程$/);
  assert.ok(!page.includes("复制"));
  assert.equal(page.split("十点看牙医").length, 2);
  assert.match(page, /id="turn-7"/);
  assert.ok(!html(reply.slice(1), { said: "", seq: 7 }).includes("turn-7"));
});

test("没见过的块、空的回答不影响别的", () => {
  const change = { change_id: "c1", title: "删掉了日程", kind: "event", action: "deleted", state: "current" } as Change;
  const reply = [{ type: "以后加的" }, { type: "change", change }, { type: "change" }, { type: "text", text: "删好了" }] as ReplyBlock[];
  assert.match(words(reply), /^删掉 删掉了日程 删好了/);
  assert.equal(words([], { ending: "没见过的", ending_note: null }), "删掉");
});

// ---------- 重新回答、接着写、以前的回答、出处 ----------

const answered: ReplyBlock[] = [{ type: "text", text: "原来的回答" }];
const offered = { available: true, reason: null };
const refused = { available: false, reason: "这一轮已经办过事了" };
const buttons = (page: string) => [...page.matchAll(/<button[^>]*>.*?<\/button>/gs)].map(([button]) => wordsOf(button) || /aria-label="([^"]*)"/.exec(button)?.[1]);

test("最后一轮下面的按钮：复制、接着写、重新回答；不给的不显示；做不了的照样摆着、标明现在点不了", () => {
  assert.deepEqual(buttons(html(answered)), ["复制"]);
  assert.deepEqual(buttons(html(answered, { regenerate: offered, continue_writing: offered })), ["复制", "接着写", "重新回答"]);
  assert.deepEqual(buttons(html(answered, { regenerate: offered }, false, null, false)), ["复制"]); // 正在答别的、有一句没发出去
  const off = html(answered, { regenerate: refused, continue_writing: null });
  assert.match(off, /<button[^>]*class="act off"[^>]*aria-disabled="true"/);
  assert.ok(!wordsOf(off).includes("办过事")); // 原因点了才写
  assert.deepEqual(buttons(html([], { regenerate: offered, ending: "stopped", ending_note: "停下了" })), ["重新回答"]); // 没有回答的也能重新回答
});

test("有以前的回答才有「2 / 2」那一排；没有、旧服务端没给这一项的都没有", () => {
  assert.match(words(answered, { versions: 1, regenerate: offered }), /重新回答 2 \/ 2$/);
  for (const versions of [0, undefined]) assert.ok(!words(answered, { versions }).includes("/"));
});

const web: CitedSource = { number: 1, kind: "web", title: "甲的价格", site: "a.example", url: "https://www.a.example/1", research_task_id: null };
const cited = (sources: CitedSource[], more: Partial<ReplyBlock> = {}): ReplyBlock[] => [
  { type: "text", text: "甲便宜。乙贵。", passages: [{ text: "甲便宜。", sources: [1] }, { text: "乙贵。", sources: [] }], ...more },
  { type: "sources", sources },
];

test("出处：标题、网站名，网页在新窗口打开；后台调查打开那个调查；不是网址的、没见过的种类照样写、不能点", () => {
  const research: CitedSource = { number: 2, kind: "research", title: "哪个好", site: "后台调查", url: null, research_task_id: 7 };
  const page = html(cited([web, research, { ...web, number: 3, kind: "以后加的", title: "一本书", site: "图书馆", url: "javascript:alert(1)" }]));
  assert.match(page, /<a [^>]*href="https:\/\/www\.a\.example\/1" target="_blank" rel="noopener noreferrer"/);
  assert.match(page, /<a [^>]*href="\/me\/research\/7"/);
  assert.ok(!page.includes("javascript:"));
  assert.match(wordsOf(page), /甲便宜。 1 乙贵。 出处 1 甲的价格 a\.example 2 哪个好 后台调查 3 一本书 图书馆/);
});

test("出处多的先列三条；没有出处时和以前一样", () => {
  const many = Array.from({ length: 7 }, (_, index) => ({ ...web, number: index + 1, title: `第 ${index + 1} 条` }));
  assert.match(words(cited(many)), /第 3 条 a\.example 看全部 7 个$/);
  assert.equal(html([{ type: "text", text: "甲便宜。" }, { type: "sources", sources: [] }]), html([{ type: "text", text: "甲便宜。" }]));
  assert.ok(!html(answered).match(/cite|sources/));
  assert.equal(html(cited([], { passages: [{ text: "甲便宜。乙贵。", sources: [9] }] })), html([{ type: "text", text: "甲便宜。乙贵。" }])); // 引用的那条没列出来：不标
});

test("到了输出上限的：系统补的那句另外写，不在回答里", () => {
  assert.match(html([{ type: "text", text: "写到一半（没写完）", tail_note: "（没写完）" }]), /<p>写到一半<\/p><\/div><p class="cap">（没写完）<\/p>/);
});

const liveOf = (kind: "regenerate" | "continue", blocks: LiveBlock[], more: Partial<LiveTurn> = {}): LiveTurn => ({
  request: { kind, seq: 1 }, blocks, thinking: null, turnId: "t1", answering: true, ending: null, failure: null, notSent: false, storedSeq: null, sinceSeq: 1, stopping: false,
  replaces: "/0", turnChanged: null, ...more,
});
const during = (kind: "regenerate" | "continue", blocks: LiveBlock[], more: Partial<LiveTurn> = {}, reply = answered) => html(reply, { regenerate: offered }, false, liveOf(kind, blocks, more), false);

test("正在重新回答：还没收下时画原来的，收下了拿掉、说在想，然后是新写的；没换成的画回原来的；期间没有按钮", () => {
  const text: LiveBlock[] = [{ type: "text", text: "新的" }];
  assert.equal(wordsOf(during("regenerate", [], { turnId: null })), "删掉 原来的回答 haro 在想…… 停止");
  assert.equal(wordsOf(during("regenerate", [])), "删掉 haro 在想…… 停止");
  assert.equal(wordsOf(during("regenerate", text)), "删掉 新的");
  assert.ok(!during("regenerate", text).includes("<button"));
  assert.equal(wordsOf(during("regenerate", text, { answering: false, turnChanged: false })), "删掉 原来的回答");
  assert.equal(wordsOf(during("regenerate", text, { answering: false, failure: { kind: "cut" } })), "删掉 新的");
  assert.equal(wordsOf(during("regenerate", [], { answering: false, failure: { kind: "cut" } })), "删掉 原来的回答"); // 一个字都没写就断了：不能空着
});

test("正在接着写：接在原来最后一段后面，补的那句拿掉；标还在原来的地方，出处换成新给的", () => {
  const half = cited([web], { text: "甲便宜。乙（没写完）", tail_note: "（没写完）", passages: [{ text: "甲便宜。", sources: [1] }, { text: "乙（没写完）", sources: [] }] });
  assert.match(wordsOf(during("continue", [], {}, half)), /甲便宜。 1 乙 出处 1 甲的价格 a\.example haro 在想…… 停止$/);
  const page = wordsOf(during("continue", [{ type: "text", text: "贵。" }], {}, half));
  assert.match(page, /甲便宜。 1 乙贵。 出处 1 甲的价格 a\.example$/);
  const more = wordsOf(during("continue", [{ type: "text", text: "贵。" }, { type: "sources", sources: [web, { ...web, number: 2, title: "乙的价格" }] }], {}, half));
  assert.match(more, /乙贵。 出处 1 甲的价格 a\.example 2 乙的价格 a\.example$/);
});

test("没换成时的说明：写原因、原来的还在，没有「重发」；说一句的照旧能重发", () => {
  const note = (live: LiveTurn) => wordsOf(render(createElement(LiveView, { live, conversationId: "c", onResend: () => undefined, onDismiss: () => undefined, onTakeBack: () => undefined })));
  const ended = { answering: false, notSent: true };
  assert.equal(note(liveOf("regenerate", [], { ...ended, failure: { kind: "problem", message: "正在答：等它答完再试", code: "conflict" } })), "没有换成新的回答 正在答：等它答完再试 知道了");
  assert.equal(note(liveOf("regenerate", [], { ...ended, failure: { kind: "kept" } })), "没有换成新的回答 原来的回答还在，可以再点一次。 知道了");
  assert.match(note(liveOf("continue", [], { answering: false, turnChanged: true, failure: { kind: "problem", message: "写到一半出错了", code: "generation_failed" } })), /^没有写完 写到一半出错了/);
  for (const kind of ["cut", "unsure"] as const) assert.match(note(liveOf("continue", [], { answering: false, failure: { kind } })), /^连接断了 .*原来的回答还在/);
  assert.equal(note(liveOf("regenerate", [{ type: "text", text: "新" }])), ""); // 还在写：画在那一轮里
  assert.match(note({ ...liveOf("regenerate", []), ...ended, request: { kind: "message", text: "你好", pictures: [], files: [], about: null, tier: null }, failure: { kind: "problem", message: "正在答", code: "conflict" } }), /^你好 这一句没发出去 正在答 重发 知道了$/);
});

// ---------- 哪一档、正在想 ----------

const choice = (tier: string, label: string) => ({ tier, label, description: "", available: true, reason: null, switch_note: null });
const withTiers = (labels: [string, string][], run: () => void) => {
  const initial = useTiers.getInitialState(); // 渲染成 HTML 时 zustand 交出的是最初的状态：直接改它
  initial.choices = labels.map(([tier, label]) => choice(tier, label));
  try {
    run();
  } finally {
    initial.choices = [];
  }
};

test("难题答的标出来；最后一轮能换另一档重新回答：没有另一档的不给，下面的说明里已经有的不重复给", () => {
  assert.match(words(answered, { tier: "hard", tier_label: "难题" }), /原来的回答 难题$/);
  assert.equal(words(answered, { tier: "daily", tier_label: null }), "删掉 原来的回答");
  assert.deepEqual(buttons(html(answered, { regenerate: offered })), ["复制", "重新回答"]); // 还没读到能选哪几档
  withTiers([["daily", "日常"]], () => {
    assert.deepEqual(buttons(html(answered, { regenerate: offered })), ["复制", "重新回答"]);
    assert.deepEqual(buttons(html(answered, { regenerate: offered, tier: "hard" })), ["复制", "重新回答", "用「日常」重新回答"]); // 难题用不了了，以前难题答的还能换回日常
  });
  withTiers([["daily", "日常"], ["hard", "难题"]], () => {
    assert.deepEqual(buttons(html(answered, { regenerate: offered })), ["复制", "重新回答", "用「难题」重新回答"]); // 以前答的不知道哪一档：当成日常
    assert.deepEqual(buttons(html(answered, { regenerate: offered, tier: "hard" })), ["复制", "重新回答", "用「日常」重新回答"]);
    assert.deepEqual(buttons(html(answered)), ["复制"]);
    const failed = render(createElement(TurnView, { turn: { seq: 1, at: null, said: "删掉", reply: answered, regenerate: offered, tier: "hard" }, conversationId: "c", busy: false, explained: true, live: null, revisable: true, offeredBelow: true }));
    assert.deepEqual(buttons(failed), ["复制", "重新回答"]);
  });
});

test("正在想：写服务端给的字和想了多久，旁边能停；读屏不跟着每秒念；写到一半又想的也写", () => {
  const thinking = (seconds: number) => ({ label: "正在想", seconds, at: Date.now() });
  const page = during("regenerate", [], { thinking: thinking(7) });
  assert.equal(wordsOf(page), "删掉 正在想 7 秒 停止");
  assert.match(page, /<span role="status">正在想<\/span><span class="num" role="timer">/);
  assert.match(wordsOf(during("regenerate", [], { thinking: thinking(125) })), /正在想 2 分 5 秒 停止$/);
  const again = during("regenerate", [{ type: "text", text: "先查一下" }], { thinking: thinking(3) });
  assert.match(wordsOf(again), /先查一下 正在想 3 秒 停止$/);
  assert.ok(!again.includes("streaming")); // 在想的时候光标不闪
});

test("难题答到一半停了：说明下面给「用日常重新回答」；别的原因、接着写的不给", () => {
  const note = (live: LiveTurn) => buttons(render(createElement(LiveView, { live, conversationId: "c", onResend: () => undefined, onDismiss: () => undefined, onTakeBack: () => undefined })));
  const failed = (code: string | null) => ({ answering: false, storedSeq: 1, failure: { kind: "problem" as const, message: "停了", code } });
  const message = { kind: "message" as const, text: "你好", pictures: [], files: [], about: null, tier: null };
  withTiers([["daily", "日常"], ["hard", "难题"]], () => {
    for (const code of ["thinking_timeout", "hard_budget_reached", "hard_unavailable"]) assert.deepEqual(note({ ...liveOf("regenerate", [], failed(code)), request: message }), ["用「日常」重新回答", "知道了"]);
    assert.deepEqual(note({ ...liveOf("regenerate", [], failed("generation_failed")), request: message }), ["知道了"]);
    assert.deepEqual(note(liveOf("regenerate", [], failed("hard_budget_reached"))), ["用「日常」重新回答", "知道了"]);
    assert.deepEqual(note(liveOf("continue", [], failed("hard_budget_reached"))), ["知道了"]);
  });
});

test("出处的标题照服务端写的；这次看过的网页不写编号", () => {
  const listed = (kind: string, label: string): ReplyBlock[] => [{ type: "text", text: "甲便宜。" }, { type: "sources", sources: [web], sources_kind: kind, sources_label: label }];
  assert.match(words(listed("consulted", "这次看过的网页")), /这次看过的网页 甲的价格 a\.example$/);
  assert.match(words(listed("cited", "引用的资料")), /引用的资料 1 甲的价格 a\.example$/);
  const live = during("regenerate", [{ type: "sources", sources: [web], kind: "consulted", label: "这次看过的网页" }]);
  assert.match(wordsOf(live), /这次看过的网页 甲的价格 a\.example$/);
});

test("带图的一轮：几张都在、按顺序，每张能点开；只发图不画空的气泡；以前的服务端只给第一张的照样显示", () => {
  const shown = html([], { said: "", attachments: ["a1", "a2", "a3"], attachment: "a1" });
  assert.deepEqual([shown.match(/class="cell"/g)?.length, shown.includes("me-pics n3"), shown.includes("me-msg")], [3, true, false]);
  assert.deepEqual([...shown.matchAll(/aria-label="看大图：([^"]*)"/g)].map((found) => found[1]), ["第 1 张图（共 3 张）", "第 2 张图（共 3 张）", "第 3 张图（共 3 张）"]);
  assert.equal(html([], { attachment: "a1" }).match(/class="cell"/g)?.length, 1);
  assert.ok(!html([], { attachments: [] }).includes("me-pics"));
});

test("交了的小票：卡片照记录里的画；看不到的写原因；少了内容的跳过", () => {
  const receipt = { receipt_id: "r1", receipt: null, note: "这张小票已经不在了" };
  assert.equal(words([{ type: "receipt", receipt }, { type: "receipt" }, { type: "text", text: "收下了" }]), "删掉 这张小票已经不在了 收下了");
});

test("不知道收到没有的那一句：能放回输入框，不会一点就没了；查过没有的还能重发", () => {
  const live = (notSent: boolean): LiveTurn => ({
    request: { kind: "message", text: "看看这张", pictures: [], files: [], about: null, tier: null }, blocks: [], thinking: null, turnId: null, answering: false, ending: null,
    failure: { kind: "unsure" }, notSent, storedSeq: null, sinceSeq: 0, stopping: false, replaces: "", turnChanged: null,
  });
  const shown = (notSent: boolean) => wordsOf(render(createElement(LiveView, { live: live(notSent), conversationId: "c1", onResend: () => undefined, onDismiss: () => undefined, onTakeBack: () => undefined })));
  assert.match(shown(false), /看看这张 连接断了 .* 放回输入框$/);
  assert.match(shown(true), /没查到这一句 .* 重发 放回输入框$/);
});
