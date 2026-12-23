import assert from "node:assert/strict";
import { after, test } from "node:test";

import type { MemoryItem, MemoryPage } from "@/api/generated/model";

import { openBrowser } from "../../testing/browser.ts";
import { draftOf, importOf, itemOf, pageOf } from "../../testing/memory.ts";

const browser = await openBrowser();
const { createElement } = await import("react");
const { render, wordsOf } = await import("../../testing/render.ts");
const { patchOf, shownAtOnce } = await import("./edits.ts");
const { MemoryRow, talkHref } = await import("./MemoryRow.tsx");
const { MemoryContents } = await import("./MemoryContents.tsx");
const { DraftRow } = await import("./DraftRow.tsx");
const { MemoryForm } = await import("./MemoryForm.tsx");
const { SortingImport } = await import("./SortingImport.tsx");
const { newer } = await import("./useMemoryImport.ts");
const { useMemory } = await import("../../stores/memory.ts");
after(() => browser.close());

const groups = [{ key: "you", title: "你" }, { key: "habits", title: "习惯和喜好" }];
const row = (more: Partial<MemoryItem>, props: object = {}) => render(createElement(MemoryRow, { item: itemOf("不吃香菜", more), groups, ...props }));
const contents = (page: MemoryPage | null, error: string | null = null) => {
  // 服务端渲染时 zustand 给的是最初的样子：直接换掉最初的那份
  Object.assign(useMemory.getInitialState(), { page, error });
  return render(createElement(MemoryContents, { at: null }));
};

test("改一条只交改了的几项；什么都没改不交", () => {
  const item = { text: "爱吃牛肉", group: "habits", carry: "usual" };
  assert.equal(patchOf(item, { ...item, text: " 爱吃牛肉 " }), null);
  assert.deepEqual(patchOf(item, { text: "不吃牛肉", group: "you", carry: "usual" }), { text: "不吃牛肉", group: "you" });
  assert.deepEqual(patchOf(item, { ...item, carry: "essential" }), { carry: "essential" });
});

test("一条：谁记的、哪次聊天说的、新的、永远带着都标着；没见过的值照样显示", () => {
  const words = wordsOf(row({ is_new: true, carry_label: "永远带着", source: { conversation_id: "c1", seq: 7 }, source_label: "12月20日在「周末去哪」里说的" }));
  assert.equal(words, "不吃香菜 新 永远带着 haro 自己记的 · 12月20日在「周末去哪」里说的");
  assert.equal(talkHref({ conversation_id: "c1", seq: 7 }), "/chat/c1#turn-7");
  assert.match(wordsOf(row({ origin: "以后加的", origin_label: "管家记的", carry: "以后加的" })), /管家记的 · .*记的/);
  assert.match(wordsOf(row({ recorded_at: null })), /haro 自己记的$/);
});

test("最近新记的不用点开就能去掉；去掉了的给找回、写什么时候前；搜到的自己写的一行没有去掉", () => {
  assert.match(row({}, { quick: true }), /<button[^>]*>去掉<\/button>/);
  assert.doesNotMatch(row({}), /去掉<\/button>/);
  const removed = row({ removed_at: "2026-12-20T03:00:00Z", restorable_until: "2027-01-19T03:00:00Z" });
  assert.match(removed, /<button[^>]*>找回<\/button>/);
  assert.match(wordsOf(removed), /去掉的，1\/19 前能找回/);
  assert.doesNotMatch(row({ can_remove: false, can_edit: false }, { quick: true }), /去掉<\/button>/);
});

test("背景（总是带着）的改不了什么时候带着，框里没有那一项", () => {
  const form = (carry: string) => render(createElement(MemoryForm, { item: { text: "在学潜水", group: "habits", carry }, groups, onSave: async () => null, onCancel: () => undefined }));
  assert.ok(form("usual").includes("永远带着") && form("usual").includes('<option value="habits" selected="">习惯和喜好</option>'));
  assert.ok(!form("always").includes("永远带着") && form("always").includes("放在哪一组"));
});

test("整页：五组都在，空的写明；没看过的摊开、都看过了收成一行；要他挑的、搬过来的入口有才出", () => {
  const empty = wordsOf(contents(pageOf([])));
  for (const part of ["最近新记的", "haro 自己记 已经记下的照样用", "关于你 还没写", "关于这个家 还没写", "习惯和喜好 还没有记下什么", "每次说话都带着的 0 / 1500 字"]) assert.ok(empty.includes(part), `没有「${part}」：${empty}`);
  assert.ok(!empty.includes("去掉的") && !empty.includes("快放不下"));
  const fresh = pageOf([itemOf("怕冷", { is_new: true }), itemOf("早起", { removed_at: "2026-12-20T03:00:00Z" })]);
  assert.match(wordsOf(contents(fresh)), /最近新记的 收起来 .*怕冷 新 .*去掉的 看去掉的 1 条/);
  assert.match(wordsOf(contents({ ...fresh, recent: { ...fresh.recent, unseen: 0 } })), /最近新记的 看这几条 1 条，都看过了/);
  const full = contents(pageOf([], { attention: { title: "快放不下了", note: "请你挑", items: [itemOf("很长的", { carry: "usual" })] }, import: { import_id: "i9", state: "ready", title: "搬过来的整理好了", note: "3 条" } }));
  assert.match(wordsOf(full), /搬过来的整理好了 3 条 .*快放不下了 请你挑 很长的/);
  assert.ok(full.includes('href="/me/memory/import/i9"'));
  assert.match(wordsOf(contents(null, "连接断了")), /^连接断了$/);
});

test("几百条的先摆一部分，写明还能再看几条", () => {
  const html = contents(pageOf(Array.from({ length: 300 }, (_, index) => itemOf(`第 ${index} 条`))));
  assert.ok(html.includes(`第 ${shownAtOnce - 1} 条`) && !html.includes(`第 ${shownAtOnce} 条`));
  assert.match(wordsOf(html), new RegExp(`再看 ${shownAtOnce * 2} 条`));
});

test("草稿的一条：新的是一个勾；和记着的不一样的把原来那条摆出来，三种都能选", () => {
  const draft = (item = draftOf("1"), chosen = item.choice) => render(createElement(DraftRow, { item, groups, chosen, onChoose: () => undefined, onEdit: async () => null }));
  assert.match(draft(), /type="checkbox"[^>]*checked/);
  assert.doesNotMatch(draft(draftOf("1"), "skip"), /checked=""/);
  const conflict = draftOf("2", {
    text: "不吃牛肉", choice: "skip", carry_label: "永远带着", relation: { kind: "conflict", label: "和记着的不一样", text: "最爱吃牛排" },
    choices: [{ value: "skip", label: "留着原来的" }, { value: "replace", label: "换成这条" }, { value: "add", label: "两条都留" }],
  });
  assert.equal(wordsOf(draft(conflict)), "不吃牛肉 永远带着 和记着的不一样 最爱吃牛排 留着原来的 换成这条 两条都留");
  assert.match(draft(conflict, "replace"), /aria-selected="true"[^>]*>换成这条/);
});

test("搬过来的一份：先发的后到时不盖回去；存了、整理好了的一定是后来的", () => {
  const [sorting, ready, edited, saved] = [importOf("sorting"), importOf("ready"), importOf("ready", [], { revision: 2 }), importOf("saved")];
  assert.deepEqual([newer(null, sorting), newer(sorting, ready), newer(ready, edited), newer(edited, saved)], [true, true, true, true]);
  assert.deepEqual([newer(edited, ready), newer(ready, sorting), newer(saved, edited)], [false, false, false]);
  assert.equal(newer(edited, edited), true); // 一样的照收：说明可能变了
});

test("正在整理：写明在做哪一步、做到哪了；只有一段的不画进度条", () => {
  const sorting = (progress: { done: number; total: number; label: string } | null) =>
    render(createElement(SortingImport, { view: importOf("sorting", [], { title: "正在整理", note: "可以先去做别的", progress }), onCancel: () => undefined }));
  const comparing = sorting({ done: 3, total: 7, label: "第 2 步，共 2 步：找重复的（3/7）" });
  assert.equal(wordsOf(comparing), "正在整理 可以先去做别的 第 2 步，共 2 步：找重复的（3/7） 取消");
  assert.match(comparing, /class="bar/);
  assert.doesNotMatch(sorting({ done: 0, total: 1, label: "第 1 步" }), /class="bar/);
  assert.equal(wordsOf(sorting(null)), "正在整理 可以先去做别的 取消");
});
