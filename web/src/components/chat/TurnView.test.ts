import assert from "node:assert/strict";
import { after, test } from "node:test";

import type { Change, ConfirmationCard, ReplyBlock, Turn } from "@/api/generated/model";

import { openBrowser } from "../../testing/browser.ts";

const browser = await openBrowser();
const { createElement } = await import("react");
const { render, wordsOf } = await import("../../testing/render.ts");
const { TurnView } = await import("./TurnView.tsx");
after(() => browser.close());

const html = (reply: ReplyBlock[], turn: Partial<Turn> = {}, explained = false) =>
  render(createElement(TurnView, { turn: { seq: 1, at: null, said: "删掉", reply, ...turn }, conversationId: "voice", busy: false, explained }));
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

test("没见过的块、空的回答不影响别的", () => {
  const change = { change_id: "c1", title: "删掉了日程", kind: "event", action: "deleted", state: "current" } as Change;
  const reply = [{ type: "以后加的" }, { type: "change", change }, { type: "change" }, { type: "text", text: "删好了" }] as ReplyBlock[];
  assert.match(words(reply), /^删掉 删掉了日程 删好了/);
  assert.equal(words([], { ending: "没见过的", ending_note: null }), "删掉");
});
