import assert from "node:assert/strict";
import { after, test } from "node:test";

import type { Change } from "@/api/generated/model";

import { openBrowser } from "../../testing/browser.ts";

const browser = await openBrowser();
const { createElement } = await import("react");
const { render, wordsOf } = await import("../../testing/render.ts");
const { ChangeCard } = await import("./ChangeCard.tsx");
after(() => browser.close());

const base: Change = {
  change_id: "c1", at: "2026-12-23T03:00:00Z", kind: "event", action: "updated", scope: null, title: "改了日程", state: "current", state_note: null,
  item: { label: "看牙医", detail: "12月26日 17:00–18:00", alerts: "提前 1 小时" }, before: null,
  fields: [{ label: "时间", before: "15:00", after: "17:00" }, { label: "地点", before: null, after: "车站前" }, { label: "备注", before: "带病历", after: null }],
  conflicts: [{ event_id: "e2", title: "开会", start: "2026-12-26T08:00:00Z", end: "2026-12-26T09:00:00Z", calendar_name: null, text: "开会，12月26日 17:00–18:00" }],
  conflicts_note: "和这些安排时间撞了", undo: { available: true, redo_available: false, until: null, until_note: null, reason: null }, unavailable: false,
};
const shown = (change: Partial<Change>) => wordsOf(render(createElement(ChangeCard, { change: { ...base, ...change } })));

test("改了：标题、现在的样子、什么时候提醒、旧的 → 新的、撞车，能撤销", () => {
  const words = shown({});
  for (const part of ["改了日程", "看牙医", "提前 1 小时", "时间 15:00 17:00", "地点 没有 车站前", "备注 带病历 去掉了", "和这些安排时间撞了 开会，12月26日 17:00–18:00", "撤销"]) {
    assert.ok(words.includes(part), `没有「${part}」：${words}`);
  }
});

test("删除：按钮写「找回」；找回以后按钮写「再删掉」，不会以为点了是找回", () => {
  assert.match(shown({ action: "deleted", fields: [] }), /找回/);
  const undone = shown({ action: "deleted", fields: [], state: "undone", state_note: "已经撤销了", undo: { ...base.undo, available: false, redo_available: true } });
  assert.match(undone, /再删掉/);
  assert.doesNotMatch(undone, /找回/);
});

test("撤不了：写原因、没有按钮；和状态说的一样时只写一遍", () => {
  const html = render(createElement(ChangeCard, { change: { ...base, state: "changed", state_note: "之后又改过", undo: { ...base.undo, available: false, reason: "之后又动过，撤不了" } } }));
  assert.ok(!html.includes("<button"));
  assert.match(wordsOf(html), /之后又改过.*之后又动过，撤不了/);
  const closed = "存它的数据库现在打不开";
  const words = shown({ item: null, fields: [], conflicts: [], conflicts_note: null, state: "unknown", state_note: closed, unavailable: true, undo: { ...base.undo, available: false, reason: closed } });
  assert.equal(words.split(closed).length - 1, 1);
});

test("没见过的种类、动作、状态，和少了的字段，都照样显示", () => {
  assert.match(shown({ kind: "以后加的", action: "merged", state: "archived", state_note: "收起来了" }), /看牙医.*撤销/);
  const { change_id, title } = base;
  assert.equal(wordsOf(render(createElement(ChangeCard, { change: { change_id, title } as Change }))), "改了日程");
});

test("很长的字先给几行，能点开看全部；短的照写", () => {
  const long = "出门前要检查门窗和煤气。".repeat(20);
  const words = shown({ action: "deleted", item: { label: long, detail: null }, fields: [{ label: "内容", before: long, after: "短的" }] });
  assert.equal(words.split("看全部").length - 1, 2);
  assert.ok(!shown({ action: "deleted" }).includes("看全部"));
});

test("还在的能点进去；删掉的、撤销了的不能", () => {
  const item = { ...base.item!, note: { note_id: 1, content: "x", resident: false, essential: false, created_at: "", updated_at: "", forgotten_at: null } };
  const linked = (change: Partial<Change>) => render(createElement(ChangeCard, { change: { ...base, item, ...change } })).includes('href="/me/memory"');
  assert.equal(linked({}), true);
  assert.equal(linked({ state: "undone" }), false);
  assert.equal(linked({ action: "deleted" }), false);
});

test("要办的：打勾的卡片写着下一次是哪天，点标题去那一件，能撤销", () => {
  const todo = { todo_id: 7 } as never;
  const html = render(createElement(ChangeCard, {
    change: { ...base, kind: "todo", title: "办完了", item: { label: "交电费", detail: "每月", todo }, fields: [{ label: "下一次", before: null, after: "1月25日" }], conflicts: [], conflicts_note: null },
  }));
  assert.match(wordsOf(html), /办完了 交电费 每月 下一次 没有 1月25日 撤销/);
  assert.ok(html.includes('href="/todos/7"'));
});

test("盯着的：点标题去那一件；删掉的不能点", () => {
  const item = { label: "耳机的价格", detail: null, watch_id: 12 };
  const linked = (change: Partial<Change>) => render(createElement(ChangeCard, { change: { ...base, kind: "watch", title: "改了盯着的", item, ...change } })).includes('href="/me/watches/12"');
  assert.deepEqual([linked({}), linked({ action: "deleted" })], [true, false]);
});
