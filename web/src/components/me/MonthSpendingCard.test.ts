import assert from "node:assert/strict";
import { after, test } from "node:test";

import type { MonthSpending } from "@/api/generated/model";

import { openBrowser } from "../../testing/browser.ts";

const browser = await openBrowser();
const { createElement } = await import("react");
const { render, wordsOf } = await import("../../testing/render.ts");
const { MonthSpendingCard } = await import("./MonthSpendingCard.tsx");
after(() => browser.close());

const yen = (amount: string) => ({ amount, currency: "JPY" });
const total = (amount: string) => ({ total: yen(amount), by_currency: [], conversion_note: null });
const month: MonthSpending = { spent: total("3200"), cap: yen("14000"), remaining: yen("10700"), used_ratio: 0.24, status: "ok", can_raise: false };
const words = (more: Partial<MonthSpending> = {}) => wordsOf(render(createElement(MonthSpendingCard, { month: { ...month, ...more } })));

test("没有难题那一档、没有估计的（不是管理员、旧服务端）：和以前一样", () => {
  assert.equal(words(), words({ hard: null, estimated: null, estimated_note: null }));
  assert.ok(!words().includes("估计"));
});

test("难题单独一块：花了多少、上限、还剩、多少是估计的；到上限了只说难题停了；估计的那一句照服务端写的", () => {
  const hard = { label: "难题", spent: total("2100"), estimated: yen("100"), cap: yen("12000"), remaining: yen("9800"), used_ratio: 0.18, status: "ok" as const };
  const shown = words({ hard, estimated: yen("120"), estimated_note: "另有约 120 日元是估计的" });
  assert.match(shown, /¥3,200.*另有约 120 日元是估计的 难题 .*¥2,100 \/ 上限 ¥12,000 · 还剩 ¥9,800.*另有 ¥100 是估计的$/);
  assert.match(words({ hard: { ...hard, estimated: null, status: "reached", used_ratio: 1 } }), /这个月 正常 .*难题 到上限了，先用日常/);
});
