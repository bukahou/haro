import assert from "node:assert/strict";
import { after, test } from "node:test";

import type { Change, ExpenseDraft, Receipt, ReceiptCard, ReceiptMatch } from "@/api/generated/model";

import { openBrowser } from "../../testing/browser.ts";

const browser = await openBrowser();
const { createElement } = await import("react");
const { render, wordsOf } = await import("../../testing/render.ts");
const { ReceiptCardView } = await import("./ReceiptCard.tsx");
const { choicesOf, MatchChoice, stillThere } = await import("./MatchChoice.tsx");
const { ExpenseForm, inputOf, stateOfDraft } = await import("./ExpenseForm.tsx");
const { draftDifferences } = await import("./draftDifferences.ts");
after(() => browser.close());

const receiptOf = (more: Partial<Receipt> = {}): Receipt => ({
  receipt_id: "r1", images: ["i1"], status: "ready", created_at: "2026-12-23T00:00:00Z", revision: 1, title: "小票等你核对", detail: "麺屋，1200 日元", notes: [], refresh_after_seconds: null,
  reconciliation: null, matches: [], fixed_cost_matches: [], filing: null, ...more,
});
const change = (undo: Partial<Change["undo"]>) => ({ change_id: "c1", undo: { available: false, redo_available: false, reason: null, ...undo } }) as Change;
const html = (receipt: Receipt | null, more: Partial<ReceiptCard> = {}) => render(createElement(ReceiptCardView, { card: { receipt_id: "r1", receipt, note: null, ...more } }));

test("在读：写着在读，能点进去看；没有撤销", () => {
  const shown = html(receiptOf({ status: "parsing", title: "在读小票", detail: null, refresh_after_seconds: 3 }));
  assert.match(wordsOf(shown), /在读小票 .*读好了这里会变。 看这一张$/);
  assert.match(shown, /class="spin"/);
});

test("等核对：写明为什么没有直接入账，点去核对", () => {
  const shown = html(receiptOf({ notes: ["可能就是先前记的「午饭」", "有几处看不准"] }));
  assert.match(wordsOf(shown), /小票等你核对 麺屋，1200 日元 可能就是先前记的「午饭」 有几处看不准 去核对/);
  assert.ok(shown.includes('href="/expenses/receipt/r1"'));
});

test("已入账：按钮上的字、能不能撤照服务端说的；撤不了写原因；店名点进那笔账；交过的标出来", () => {
  const filing = { filed_by: "以后加的", merged: true, label: "合进了先前记的那笔账", undo_label: "拆开", change: change({ available: true }) };
  const confirmed = receiptOf({ status: "confirmed", title: "合进了先前记的那笔账", expense_id: "e1", filing });
  const shown = html(confirmed, { resubmitted: true });
  assert.match(wordsOf(shown), /合进了先前记的那笔账 交过了 麺屋，1200 日元 拆开/);
  assert.ok(shown.includes('href="/expenses/e1"') && !shown.includes("去核对"));
  const stuck = wordsOf(html({ ...confirmed, filing: { ...filing, change: change({ reason: "之后又改过" }) } }));
  assert.ok(stuck.endsWith("之后又改过") && !stuck.includes("拆开"), stuck);
  assert.ok(!wordsOf(html({ ...confirmed, filing: { ...filing, change: null } })).includes("拆开")); // 以前入的账没有那次改动
});

test("没读成写原因；看不到了写原因；没见过的状态照样显示", () => {
  assert.match(wordsOf(html(receiptOf({ status: "failed", title: "小票没读成", detail: null, failure_message: "太糊了，看不清" }))), /小票没读成 太糊了，看不清 补一张/);
  assert.equal(wordsOf(html(null, { note: "这张小票已经不在了" })), "这张小票已经不在了");
  assert.match(wordsOf(html(receiptOf({ status: "以后加的" as Receipt["status"], title: "转给别人了" }))), /转给别人了/);
});

test("像先前记过的：能合的给选，已经有小票的只写着、不能选", () => {
  const match = (more: Partial<ReceiptMatch>): ReceiptMatch => ({ expense_id: "e1", label: "午饭", detail: "12月20日，1200 日元", likely: true, can_merge: true, note: "可能就是先前记的「午饭」", ...more });
  const shown = render(createElement(MatchChoice, { receipt: { matches: [match({}), match({ expense_id: "e2", label: "麺屋", can_merge: false, note: "可能交过了：「麺屋」已经有小票" })], fixed_cost_matches: [] }, choice: { mergeInto: "e1" }, onChoose: () => undefined }));
  assert.equal(shown.match(/type="radio"/g)?.length, 2); // 合进去、另记
  assert.equal(shown.match(/checked=""/g)?.length, 1);
  assert.match(wordsOf(shown), /就是这一笔，合进去 午饭 · 12月20日.*可能交过了：「麺屋」已经有小票.*不是，另记一笔/);
});

test("像固定支出这一次的单据：列出是哪几次给选；选好的不在了（别处答过了）就不算选了", () => {
  const ask = (due_on: string, likely: boolean) => ({ fixed_cost_id: "f1", due_on, label: `电费，${due_on}`, likely, note: "可能是固定支出「电费」的单据" });
  const receipt = { matches: [], fixed_cost_matches: [ask("2026-12-25", true), ask("2026-11-25", false)] };
  const choice = { fixedCostId: "f1", dueOn: "2026-11-25" };
  const shown = render(createElement(MatchChoice, { receipt, choice, onChoose: () => undefined }));
  assert.match(wordsOf(shown), /^是不是固定支出这一次的单据？ 就是固定支出「电费，2026-12-25」那次的 .*「电费，2026-11-25」那次的 .*不是，另记一笔$/);
  assert.match(shown, /checked=""[^>]*\/><span[^>]*><span[^>]*>就是固定支出「电费，2026-11-25」/);
  assert.deepEqual([stillThere(choice, receipt), stillThere(choice, { ...receipt, fixed_cost_matches: [ask("2026-12-25", true)] }), stillThere("separate", receipt)], [true, false, true]);
  assert.equal(choicesOf({ matches: [] } as never).length, 0); // 以前的服务端没给这一项
});

const draft = (amounts: [string, boolean][]): ExpenseDraft => ({
  merchant: "麺屋", spent_at: "2026-12-20T03:00:00Z", currency: "JPY", total: "1200", uncertain: [],
  items: amounts.map(([amount, derived], index) => ({ name: `菜${index}`, amount, ...(derived && { amount_derived: true, uncertain: ["amount"] }) })),
});
const form = (of: ExpenseDraft, blocked?: string) => render(createElement(ExpenseForm, { initial: stateOfDraft(of), categories: [], busy: false, submitLabel: "确认入账", blocked, onSubmit: () => undefined }));

test("算出来的金额标出来；读不出的要主人填，填上之前不能入账；交回去不带「算出来的」", () => {
  const derived = form(draft([["1000", false], ["200", true]]));
  assert.equal(derived.match(/算出来的/g)?.length, 1);
  assert.ok(!/type="submit"[^>]*disabled/.test(derived));
  const missing = form(draft([["", false], ["200", false], ["", false]]));
  assert.match(wordsOf(missing), /第 1、3 行的金额读不出，填上才能入账/);
  assert.match(missing, /type="submit"[^>]*disabled/);
  assert.match(form(draft([["1200", false]]), "先选是不是同一笔"), /type="submit"[^>]*disabled/);
  assert.ok(!JSON.stringify(inputOf(stateOfDraft(draft([["200", true]])))).includes("derived"));
});

test("别处改过、重新读过了：只列变了的几项", () => {
  const words = { merchant: "店名", spent: "时间", total: "合计", items: "明细", images: "图片", time: (iso: string) => iso, itemsCount: (count: number) => `${count} 行`, imagesCount: (count: number) => `${count} 张` };
  const before = receiptOf({ draft: draft([["1200", false]]) });
  const after_ = receiptOf({ revision: 2, images: ["i1", "i2"], draft: { ...draft([["1200", false], ["80", false]]), total: "1280" } });
  assert.deepEqual(draftDifferences(before, after_, words), [
    { label: "图片", before: "1 张", after: "2 张" }, { label: "合计", before: "1200 JPY", after: "1280 JPY" }, { label: "明细", before: "1 行", after: "2 行" },
  ]);
  assert.deepEqual(draftDifferences(before, { ...before, revision: 2 }, words), []);
});
