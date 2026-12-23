import assert from "node:assert/strict";
import { after, test } from "node:test";

import type { PendingItem, PendingTarget } from "@/api/generated/model";

import { openBrowser } from "../../testing/browser.ts";

const browser = await openBrowser();
const { createElement } = await import("react");
const { render, wordsOf } = await import("../../testing/render.ts");
const { PendingRow, pageOfTarget } = await import("./PendingRow.tsx");
after(() => browser.close());

const item: PendingItem = {
  pending_id: "confirmation:voice:act_3", kind: "confirmation", title: "删日程", detail: "看牙医，12月24日 10:00–11:00", note: "家里提出的，10:42 前有效", at: new Date().toISOString(),
  expires_at: null, target: { screen: "conversation", conversation_id: "voice", action_id: "act_3" },
};
const html = (more: Partial<PendingItem>) => render(createElement(PendingRow, { item: { ...item, ...more } }));

test("每一类点了去能处理的那一页", () => {
  const pages: [PendingTarget, string | undefined][] = [
    [item.target, "/chat/voice#card-act_3"],
    [{ screen: "conversation", conversation_id: "a/b" }, "/chat/a%2Fb"],
    [{ screen: "receipt", receipt_id: "r1" }, "/expenses/receipt/r1"],
    [{ screen: "terminal_approvals", terminal_id: "t1" }, "/me/admin/terminals"],
    [{ screen: "accounts", account_id: "p1" }, "/me/admin/accounts"],
    [{ screen: "watch", watch_id: 7 }, "/me/watches/7"],
    [{ screen: "watch" }, undefined],
    [{ screen: "fixed_cost", fixed_cost_id: "f1", due_on: "2026-12-25" }, "/expenses/fixed/f1"],
    [{ screen: "fixed_cost" }, undefined],
    [{ screen: "fixed_costs", hint_id: "h1" }, "/expenses/fixed"],
    [{ screen: "mail", mail_id: "m/1" }, "/me/mails/m%2F1?from=pending"],
    [{ screen: "mail" }, undefined],
    [{ screen: "conversation" }, undefined], // 没给编号：不知道去哪一条
    [{ screen: "receipt" }, undefined],
    [{ screen: "以后加的", receipt_id: "r1" }, undefined],
  ];
  for (const [target, page] of pages) assert.equal(pageOfTarget(target), page, JSON.stringify(target));
});

test("写的都是接口给的；不认识的种类照样显示，不认识要去的地方的不能点，少了字段也不坏", () => {
  assert.match(wordsOf(html({})), /^删日程 .+ 看牙医，12月24日 10:00–11:00 家里提出的，10:42 前有效$/);
  assert.match(html({}), /^<a [^>]*href="\/chat\/voice#card-act_3"/);
  const strange = html({ kind: "以后加的", title: "要你签个字", detail: null, note: null, target: { screen: "以后加的" } });
  assert.match(wordsOf(strange), /^要你签个字/);
  assert.doesNotMatch(strange, /<a |<button/);
  assert.match(wordsOf(html({ detail: undefined, note: undefined, target: undefined } as never)), /^删日程/);
});

test("盯到期了的：点了看那一件，下面两个按钮就能答；没给编号的只显示", () => {
  const expired = { kind: "watch", title: "盯到期了，还接着盯吗", detail: "耳机的价格", note: "最近看到的：11,800円", target: { screen: "watch", watch_id: 7 } };
  assert.match(wordsOf(html(expired)), /^盯到期了，还接着盯吗 .+ 耳机的价格 最近看到的：11,800円 继续盯 不盯了$/);
  assert.match(html(expired), /href="\/me\/watches\/7"/);
  assert.doesNotMatch(html({ ...expired, target: { screen: "watch" } }), /<button|<a /);
});

test("固定支出这次多少：当场填，写着币种的符号；像固定支出的规律：要、不要；少了是哪一次的只能点进去", () => {
  const ask = { kind: "fixed_cost", title: "固定支出：这次多少", detail: "电费", note: "12月25日这一次", target: { screen: "fixed_cost", fixed_cost_id: "f1", due_on: "2026-12-25", currency: "JPY", currency_symbol: "¥" } };
  const shown = html(ask);
  assert.match(wordsOf(shown), /^固定支出：这次多少 .* 电费 12月25日这一次 ¥ 记上 这次没有$/);
  assert.match(shown, /<input[^>]*aria-label="固定支出：这次多少，电费，12月25日这一次，这次多少（JPY）"/);
  assert.doesNotMatch(html({ ...ask, target: { ...ask.target, due_on: undefined } }), /<input|<button/);
  const hint = { kind: "fixed_cost_hint", title: "要不要当固定支出", detail: "Netflix", note: "都是 1490 日元", target: { screen: "fixed_costs", hint_id: "h1" } };
  assert.match(wordsOf(html(hint)), /Netflix 都是 1490 日元 当固定支出 不用$/);
});
