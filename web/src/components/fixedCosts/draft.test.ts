import assert from "node:assert/strict";
import { test } from "node:test";

import type { FixedCost } from "@/api/generated/model";

import { openBrowser } from "../../testing/browser.ts";

const browser = await openBrowser();
const { draftOfFixedCost, emptyFixedCost, fixedCostInputOf, fixedCostPatchOf, missingOf, repeatChoices } = await import("./draft.ts");
await browser.close();

const rent = {
  fixed_cost_id: "f1", name: "房租", category: { key: "housing", name: "住房" }, payment_method: "银行转账", note: null, currency: "JPY", amount: { amount: "80000", currency: "JPY" },
  rrule: "FREQ=MONTHLY", repeat_label: "每月", start: "2025-01-27", next: "2026-12-27",
} as unknown as FixedCost;
const repeats = [{ rrule: "FREQ=MONTHLY", label: "每月" }, { rrule: "FREQ=YEARLY", label: "每年" }];

test("新建：没填的指得出来；金额里的逗号、全角数字认得；每次不一样的只写币种", () => {
  const empty = emptyFixedCost("JPY", "2026-12-24", "FREQ=MONTHLY");
  assert.deepEqual(missingOf(empty), ["/name", "/amount"]);
  assert.deepEqual(missingOf({ ...empty, name: "电费", varies: true, start: "" }), ["/start"]);
  assert.deepEqual(fixedCostInputOf({ ...empty, name: " 房租 ", amount: "８0,000", currency: "jpy", note: " " }), { name: "房租", rrule: "FREQ=MONTHLY", start: "2026-12-24", amount: { amount: "80000", currency: "JPY" } });
  assert.deepEqual(fixedCostInputOf({ ...empty, name: "电费", varies: true, amount: "忘了擦掉的", category: "utilities", payment: "转账" }),
    { name: "电费", rrule: "FREQ=MONTHLY", start: "2026-12-24", currency: "JPY", category: "utilities", payment_method: "转账" });
});

test("改：只交动过的几项；换了多久一次的连同从哪天起；没动过的什么都不交", () => {
  const original = draftOfFixedCost(rent);
  assert.equal(original.start, "2026-12-27"); // 改的时候写的是下一次
  const patch = (change: Partial<typeof original>) => fixedCostPatchOf(original, { ...original, ...change });
  assert.equal(patch({}), null);
  assert.equal(patch({ amount: "80,000", currency: "jpy" }), null);
  assert.deepEqual(patch({ amount: "85000" }), { amount: { amount: "85000", currency: "JPY" } });
  assert.deepEqual(patch({ varies: true }), { clear_amount: true });
  assert.deepEqual(patch({ rrule: "FREQ=YEARLY" }), { rrule: "FREQ=YEARLY", start: "2026-12-27" });
  assert.deepEqual(patch({ start: "2026-12-25" }), { start: "2026-12-25" });
  assert.deepEqual(patch({ category: "", payment: "", note: "新的说明" }), { category: "", payment_method: "", note: "新的说明" });
  const varies = draftOfFixedCost({ ...rent, amount: null } as FixedCost);
  assert.deepEqual(fixedCostPatchOf(varies, { ...varies, currency: "usd" }), { currency: "USD" });
  assert.deepEqual(fixedCostPatchOf(varies, { ...varies, varies: false, amount: "9" }), { amount: { amount: "9", currency: "JPY" } });
});

test("对 haro 说的「每四个月」不在能选的里面：原样留着、照服务端的字写，别的几项照改不动它", () => {
  const odd = { ...rent, rrule: "FREQ=MONTHLY;INTERVAL=4", repeat_label: "每 4 个月" } as FixedCost;
  assert.deepEqual(repeatChoices(repeats, odd)[0], { rrule: "FREQ=MONTHLY;INTERVAL=4", label: "每 4 个月" });
  assert.equal(repeatChoices(repeats, rent).length, 2);
  const original = draftOfFixedCost(odd);
  assert.deepEqual(fixedCostPatchOf(original, { ...original, name: "滤芯" }), { name: "滤芯" });
});
