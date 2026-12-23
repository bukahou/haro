import assert from "node:assert/strict";
import { test } from "node:test";

import { charsLeft } from "./charsLeft.ts";

test("离上限还早、不知道上限时不写；到了附近写还剩几个，超了是负的；上限是服务端给的多少就按多少", () => {
  assert.equal(charsLeft("一".repeat(89), 100), null);
  assert.equal(charsLeft("一".repeat(95), 100), 5);
  assert.equal(charsLeft("一".repeat(100), 100), 0);
  assert.equal(charsLeft("一".repeat(103), 100), -3);
  assert.equal(charsLeft("一".repeat(103), 1000), null);
  assert.equal(charsLeft("一".repeat(99_999), undefined), null);
});

test("一个表情算一个字，和服务端数的一样", () => {
  assert.equal(charsLeft("🥛".repeat(95), 100), 5);
  assert.equal(charsLeft("🥛".repeat(60), 100), null);
});

test("粘贴一百万字：数一遍不到 100 毫秒", () => {
  const text = "一🥛".repeat(400_000);
  const start = performance.now();
  assert.equal(charsLeft(text, 30_000), 30_000 - 800_000);
  assert.ok(performance.now() - start < 100);
});
