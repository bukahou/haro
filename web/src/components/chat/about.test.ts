import assert from "node:assert/strict";
import { after, test } from "node:test";

import type { TurnAbout } from "@/api/generated/model";

import { openBrowser } from "../../testing/browser.ts";

const browser = await openBrowser();
const { createElement } = await import("react");
const { render, wordsOf } = await import("../../testing/render.ts");
const { aboutInQuery, askHref, kindOf, readAboutName } = await import("./about.ts");
const { AboutNote, AboutSaid } = await import("./AboutTag.tsx");
after(() => browser.close());

const about = (more: Partial<TurnAbout> = {}): TurnAbout => ({ kind: "event", id: "ev1", occurrence_start: null, label: "例会", ...more });
const opened = (href: string) => aboutInQuery(new URL(href, "http://x").searchParams);

test("「问 haro」的地址说清是哪一条、重复的是哪一次；写坏了的、不认识的种类当成没带", () => {
  assert.deepEqual(opened(askHref("todo", 12)), { kind: "todo", id: "12", occurrence_start: null, label: null });
  assert.deepEqual(opened(askHref("event", "a/b?c", "2026-12-31T01:00:00Z")), { kind: "event", id: "a/b?c", occurrence_start: "2026-12-31T01:00:00Z", label: null });
  for (const query of ["", "?about=event", "?id=1", "?about=以后加的&id=1", "?about=toString&id=1"]) assert.equal(opened(`/chat/new${query}`), null);
  assert.equal(opened("/chat/new?about=event&id=1&occurrence=乱写")?.occurrence_start, null);
});

test("带着的那一条叫什么：四种各读各的；没有了的和没读到的分得清；没写店名的账用第一样东西", async () => {
  const asked: string[] = [];
  let status = 200;
  browser.serve((request, _body, response) => {
    asked.push(request.url ?? "");
    const body = status === 200 ? { title: "标题", question: "哪个好", merchant: "", items: [{ name: "牛奶" }] } : { code: status === 404 ? "not_found" : "internal", title: "x", status };
    response.writeHead(status, { "Content-Type": "application/json" }).end(JSON.stringify(body));
  });
  const names = [];
  for (const kind of ["event", "expense", "research", "todo"]) names.push(await readAboutName(about({ kind, id: "7" })));
  assert.deepEqual(names.map((name) => name.state === "read" && name.label), ["标题", "牛奶", "哪个好", "标题"]);
  assert.deepEqual(asked, ["/api/v1/calendar/events/7", "/api/v1/expenses/7", "/api/v1/research/tasks/7", "/api/v1/todos/7"]);
  await readAboutName(about({ id: "../../me" })); // 别人给的地址里写着别的路径：只当成编号
  assert.equal(asked.at(-1), "/api/v1/calendar/events/..%2F..%2Fme");
  status = 404;
  assert.deepEqual(await readAboutName(about()), { state: "gone" });
  status = 500;
  assert.deepEqual(await readAboutName(about()), { state: "unread" });
});

test("输入框上面写着带的是哪一条、哪一次，能去掉；没读到名字、已经没有了的照实写", () => {
  const note = (name: Parameters<typeof AboutNote>[0]["name"], more: Partial<TurnAbout> = {}) => render(createElement(AboutNote, { about: about(more), name, onDrop: () => undefined }));
  const page = note({ state: "read", label: "例会" }, { occurrence_start: "2026-12-31T00:00:00Z" }); // 全天的那一次记成零点
  assert.match(wordsOf(page), /^带着日程问：例会 · 12月31日周四$/);
  assert.match(page, /aria-label="不带着它问"/);
  assert.equal(wordsOf(note({ state: "unread" }, { kind: "todo" })), "带着这条要办的问");
  assert.equal(wordsOf(note({ state: "gone" }, { kind: "expense" })), "这条账目已经没有了，haro 会照实说");
});

test("记录里：写着带的是哪一条，点了去那一页；那时候已经没有了的写明、不能点；以后加的种类不坏", () => {
  const said = (more: Partial<TurnAbout> = {}, gone = true) => render(createElement(AboutSaid, { about: about(more), gone }));
  const page = said({ occurrence_start: "2026-12-31T01:00:00Z" });
  assert.match(wordsOf(page), /^例会 12月31日周四$/);
  assert.ok(page.includes(`href="${kindOf(about())?.page(about({ occurrence_start: "2026-12-31T01:00:00Z" })).replace(/&/g, "&amp;")}"`), page);
  for (const [kind, href] of [["expense", "/expenses/7"], ["research", "/me/research/7"], ["todo", "/todos/7"]]) assert.ok(said({ kind, id: "7" }).includes(`href="${href}"`));
  assert.equal(wordsOf(said({ label: null })), "说的时候，这条日程已经没有了");
  assert.ok(!said({ label: null }).includes("href"));
  assert.equal(wordsOf(said({ label: null }, false)), "日程"); // 正在说的那一句，只是还没读到名字
  assert.equal(wordsOf(said({ kind: "以后加的" })), "例会");
  assert.equal(render(createElement(AboutSaid, { about: undefined, gone: true })), "");
});
