import assert from "node:assert/strict";
import { test } from "node:test";

import { openBrowser } from "../testing/browser.ts";
import { mailOf, recipientOf } from "../testing/mail.ts";

const browser = await openBrowser();
const { addressProblem, alreadySaved, changedElsewhere, editOf, listOf, textOf } = await import("./mailDraft.ts");
await browser.close();

const base = mailOf("m1", { cc: [recipientOf("li@example.com")] });
const draftOf = (touched: object, problems = {}) => ({ base, touched, message: null, problems });

test("只交动过、真的不一样的几项，带着是照哪一版改的；一样的、只多了空行的不交", () => {
  assert.equal(editOf(draftOf({}), base), null);
  assert.equal(editOf(draftOf({ to: ["wang@example.com ", ""], body: base.body, subject: base.subject }), base), null);
  assert.deepEqual(editOf(draftOf({ body: "改了" }), { ...base, version: 3 }), { version: 3, body: "改了" });
  assert.deepEqual(editOf(draftOf({ cc: ["  "] }), base), { version: 1, cc: [] });
});

test("地址没变的留着名字，换了地址的不带原来的名字", () => {
  assert.deepEqual(editOf(draftOf({ to: ["WANG@example.com", "", "new@example.com"] }), base)?.to, [{ address: "WANG@example.com", name: "小王" }, { address: "new@example.com" }]);
});

test("没动过的框里是最新的那一版，动过的是他写的", () => {
  const latest = { ...base, version: 2, subject: "新标题", to: [recipientOf("zhou@example.com")] };
  const draft = draftOf({ body: "我写的" });
  assert.deepEqual([textOf(draft, latest, "subject"), textOf(draft, latest, "body"), listOf(draft, latest, "to")], ["新标题", "我写的", ["zhou@example.com"]]);
  assert.deepEqual(changedElsewhere(draft, latest), []); // 他没动过的不用问
  assert.deepEqual(changedElsewhere(draftOf({ body: "我写的", to: ["a@b.co"] }), { ...latest, body: "别处写的" }), ["to", "body"]);
});

test("没收到回答时认得出是不是存成了：要是下一版、就是交的那些；空白和大小写是服务端收拾的", () => {
  const edit = { version: 1, to: [{ address: "New@Example.com" }], body: "第一行\r\n\r\n第二行  " };
  const saved = { ...base, version: 2, to: [recipientOf("New@example.com")], body: "第一行\n\n第二行" };
  assert.equal(alreadySaved(edit, saved), true);
  assert.equal(alreadySaved(edit, { ...saved, version: 1 }), false);
  assert.equal(alreadySaved(edit, { ...saved, body: "别的" }), false);
  assert.equal(alreadySaved(edit, { ...saved, to: [recipientOf("wang@example.com")] }), false);
});

test("哪一个地址不对：交的时候去掉了空行，说明还是写在那一行下面", () => {
  const draft = draftOf({ to: ["a@example.com", " ", "li"] }, { "/to/1/address": "要写完整的邮箱地址", "/cc/0": "不对" });
  assert.deepEqual([0, 1, 2].map((row) => addressProblem(draft, base, "to", row)), [undefined, undefined, "要写完整的邮箱地址"]);
  assert.equal(addressProblem(draft, base, "cc", 0), "不对");
});
