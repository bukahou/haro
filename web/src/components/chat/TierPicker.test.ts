import assert from "node:assert/strict";
import { after, test } from "node:test";

import type { AnswerTierList } from "@/api/generated/model";
import type { ReturnedMessage } from "@/stores/chat";

import { openBrowser } from "../../testing/browser.ts";

const browser = await openBrowser();
const { createElement } = await import("react");
const { render, wordsOf } = await import("../../testing/render.ts");
const { TierChooser, TierPicker } = await import("./TierPicker.tsx");
const { Composer } = await import("./Composer.tsx");
const { useTiers } = await import("../../stores/tiers.ts");
after(() => browser.close());

const daily = { tier: "daily", label: "日常", description: "答得快", available: true, reason: null, switch_note: null };
const hard = { tier: "hard", label: "难题", description: "想得更久", available: true, reason: null, switch_note: "第一句大约 60 日元" };
// 渲染成 HTML 时 zustand 交出的是最初的状态：直接改它
const offer = (state: { choices: AnswerTierList["choices"] }) => void Object.assign(useTiers.getInitialState(), state);
const nothing = () => undefined;
const chooser = (list: Partial<AnswerTierList>, now = "daily") =>
  render(createElement(TierChooser, { list: { current: now, can_change: true, choices: [daily, hard], ...list }, now, onKeep: nothing, onNext: nothing }));

test("开关：只有一档的账号没有；有难题的写着现在这一档，难题的显眼一点", () => {
  const picker = (current: string) => render(createElement(TierPicker, { conversationId: "c", current, onKeep: nothing, onNext: nothing }));
  offer({ choices: [] });
  assert.equal(picker("daily"), "");
  offer({ choices: [daily] });
  assert.equal(picker("hard"), "");
  offer({ choices: [daily, hard] });
  assert.match(picker("daily"), /class="chip tier-chip".*aria-label="回答用「日常」，点开可以换"/);
  assert.match(picker("hard"), /class="chip tier-chip on".*难题/);
  assert.equal(wordsOf(picker("以后加的")), "日常");
});

test("点开：每一档的名字、说明、现在用的是哪个；没换别的时两个按钮都点不了，花费先不写", () => {
  const page = chooser({});
  assert.equal(wordsOf(page), "用哪一档回答 日常 · 现在用的 答得快 难题 想得更久 取消 只用在下一句 这条对话都用");
  assert.equal(page.match(/<button[^>]*disabled=""/g)?.length, 2);
});

test("用不了的写原因、不能选；现在就用着的那一档到上限了，照样标着；固定日常的那条只能单独一句换", () => {
  const reached = { ...hard, available: false, reason: "难题这个月到上限了", switch_note: null };
  const page = chooser({ choices: [daily, reached] });
  assert.match(page, /难题<\/span>.*难题这个月到上限了/);
  assert.equal(page.match(/<input[^>]*disabled=""/g)?.length, 1);
  assert.equal(chooser({ choices: [daily, reached] }, "hard").match(/<input[^>]*disabled=""/g), null);
  const voice = wordsOf(chooser({ can_change: false }));
  assert.match(voice, /这条对话固定用「日常」，只能单独一句换。 取消 只用在下一句$/);
});

test("没发出去的那一句：字放回输入框，写原因，能换成日常再发；别的原因只写原因", () => {
  const returned = (code: string | null): ReturnedMessage => ({ text: "这道题怎么证", message: "难题这个月到上限了", code });
  const composer = (more: object) => render(createElement(Composer, { tray: "c1", busy: false, onSend: nothing, onStop: nothing, tier: "daily", placeholder: "说点什么", ...more }));
  const buttons = (page: string) => wordsOf(page.slice(0, page.indexOf("composer-inner")).replace(/^.*?<button/s, "<button"));
  const once = composer({ returned: returned("hard_budget_reached"), nextTier: "hard" });
  assert.match(once, /<textarea[^>]*>这道题怎么证<\/textarea>/);
  assert.match(wordsOf(once), /^这一句没发出去 难题这个月到上限了 用「日常」再发 知道了 只有下一句用「难题」/);
  assert.match(buttons(composer({ returned: returned("hard_unavailable"), resend: "both" })), /^这一句用「日常」再发 整条对话换成「日常」再发 知道了/);
  assert.match(buttons(composer({ returned: returned("hard_unavailable"), resend: "keep" })), /^整条对话换成「日常」再发 知道了/);
  assert.match(buttons(composer({ returned: returned(null), resend: "keep" })), /^知道了/);
  assert.ok(!composer({}).includes("returned"));
});
