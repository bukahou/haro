import assert from "node:assert/strict";
import type { ServerResponse } from "node:http";
import { after, beforeEach, test } from "node:test";

import type { Change } from "@/api/generated/model";

import { openBrowser } from "../testing/browser.ts";
import { until } from "../testing/until.ts";

const browser = await openBrowser();
const { useSession } = await import("../auth/session.ts");
const { changesOf, latestChange, nextRead, useChanges } = await import("./changes.ts");
after(() => browser.close());

const changeOf = (id: string, more: Partial<Change> = {}): Change => ({
  change_id: id, at: "2026-12-23T03:00:00Z", kind: "expense", action: "deleted", scope: null, title: "删掉了一笔账", state: "current", state_note: null, item: null,
  before: null, fields: [], conflicts: [], conflicts_note: null, undo: { available: true, redo_available: false, until: null, until_note: null, reason: null },
  unavailable: false, ...more,
});
const undone = (id: string) => changeOf(id, { state: "undone", undo: { available: false, redo_available: true, until: null, until_note: null, reason: null } });

const json = (response: ServerResponse, body: unknown) => void response.writeHead(200, { "Content-Type": "application/json" }).end(JSON.stringify(body));
const conflict = (response: ServerResponse, detail: string) =>
  void response.writeHead(409, { "Content-Type": "application/problem+json" }).end(JSON.stringify({ code: "conflict", title: "Conflict", status: 409, detail }));

let asked: string[] = []; // 收到过的请求（概览的不算）
let overviews = 0;
let answer: (path: string, response: ServerResponse) => void;

beforeEach(() => {
  [asked, overviews] = [[], 0];
  useSession.getState().signIn({ accessToken: "a", refreshToken: "r" });
  useChanges.setState({ known: {}, acting: {}, troubles: {}, list: null, touched: 0 });
  browser.serve((request, _body, response) => {
    const url = decodeURIComponent(request.url ?? "").replace("/api/v1", "");
    if (url.startsWith("/me/overview")) return (overviews++, json(response, { expenses: null }));
    asked.push(`${request.method} ${url}`);
    answer(url, response);
  });
});

const store = () => useChanges.getState();
const shown = (id: string) => ({ state: store().known[id]?.change.state, trouble: store().troubles[id]?.kind, acting: store().acting[id] });

test("撤销：换成服务端给的样子，开着的几页和侧栏的数重新读", async () => {
  store().learn([changeOf("c1")], nextRead());
  answer = (_url, response) => json(response, undone("c1"));
  await store().step("c1", "undo");
  assert.deepEqual(shown("c1"), { state: "undone", trouble: undefined, acting: undefined });
  assert.deepEqual(asked, ["POST /changes/c1/undo"]);
  assert.equal(store().touched, 1);
  await until("侧栏的数重新读", () => overviews === 1);
});

test("连点两下只做一次；找回走另一个接口", async () => {
  answer = (_url, response) => setTimeout(() => json(response, changeOf("c1")), 20);
  await Promise.all([store().step("c1", "redo"), store().step("c1", "redo")]);
  assert.deepEqual(asked, ["POST /changes/c1/redo"]);
});

test("409：写服务端给的原因，这一条重新取一次", async () => {
  store().learn([changeOf("c1")], nextRead());
  answer = (url, response) => (url.endsWith("/undo") ? conflict(response, "之后又动过，撤不了") : json(response, changeOf("c1", { state: "changed" })));
  await store().step("c1", "undo");
  assert.deepEqual(asked, ["POST /changes/c1/undo", "GET /changes/c1"]);
  assert.deepEqual(store().troubles.c1, { kind: "problem", message: "之后又动过，撤不了" });
  assert.equal(shown("c1").state, "changed");
});

test("没收到回答：重新取到了才说做成没有；取不到就说不知道，之后读到了自己改过来", async () => {
  let offline = true;
  let done = false;
  answer = (url, response) => {
    if (url.endsWith("/undo")) return void response.destroy();
    if (offline) return void response.destroy();
    json(response, done ? undone("c1") : changeOf("c1"));
  };
  store().learn([changeOf("c1")], nextRead());
  await store().step("c1", "undo");
  assert.deepEqual(shown("c1"), { state: "current", trouble: "unsure", acting: undefined });
  offline = false;
  await store().recheck("c1");
  assert.equal(shown("c1").trouble, "notDone"); // 看过了：没做成，可以再点
  [offline, done] = [true, true];
  await store().step("c1", "undo");
  assert.equal(shown("c1").trouble, "unsure");
  store().learn([undone("c1")], nextRead()); // 对话隔一会儿读到了：其实做成了
  assert.deepEqual(shown("c1"), { state: "undone", trouble: undefined, acting: undefined });
});

test("撤销之前发出去的读，晚回来也盖不掉撤销以后的样子", () => {
  const early = nextRead();
  store().learn([undone("c1")], nextRead());
  store().learn([changeOf("c1")], early);
  assert.equal(shown("c1").state, "undone");
  store().learn([changeOf("c1")], nextRead());
  assert.equal(shown("c1").state, "current");
});

const page = (ids: string[], next: string | null) => ({ changes: ids.map((id) => changeOf(id)), next_before: next, unavailable: [] });

test("最近的改动：筛选、翻页按契约的写法带；重复的不列两遍；重新读时翻出来的留着", async () => {
  const filter = { kind: ["expense"], action: ["deleted"] };
  let first = ["c5", "c4"];
  answer = (url, response) => json(response, url.includes("before=") ? page(["c4", "c3", "c2"], null) : page(first, "c4"));
  await store().open(filter);
  await Promise.all([store().loadOlder(), store().loadOlder()]);
  assert.deepEqual(asked, ["GET /changes?kind=expense&action=deleted", "GET /changes?kind=expense&action=deleted&before=c4"]);
  assert.deepEqual(store().list?.ids, ["c5", "c4", "c3", "c2"]);
  assert.equal(store().list?.nextBefore, null);
  first = ["c6", "c5"];
  await store().open(filter);
  assert.deepEqual(store().list?.ids, ["c6", "c5", "c4", "c3", "c2"]);
  first = ["c99", "c98"]; // 中间隔着没读到的：只留这一页，接着能往前翻
  await store().open(filter);
  assert.deepEqual([store().list?.ids, store().list?.nextBefore], [["c99", "c98"], "c4"]);
  answer = (_url, response) => void response.destroy();
  await store().open(filter);
  assert.deepEqual([store().list?.ids, store().list?.error], [["c99", "c98"], "连接断了，没收到回答"]); // 读不到：已经列出来的留着
});

test("换了筛选：前一个筛选晚回来的不要", async () => {
  const [slow, fast] = [{}, { kind: ["memory"] }];
  answer = (url, response) => (url.includes("kind") ? json(response, page(["m1"], null)) : setTimeout(() => json(response, page(["c1"], null)), 30));
  const late = store().open(slow);
  await store().open(fast);
  await late;
  assert.deepEqual(store().list?.ids, ["m1"]);
});

test("刚删的那一次：按动到的那一条认，不是最上面的一条", async () => {
  const of = (id: string, expenseId: string) => changeOf(id, { item: { label: "x", detail: null, expense: { expense_id: expenseId } as never } });
  answer = (_url, response) => json(response, { changes: [of("c2", "别的"), of("c1", "这笔")], next_before: null, unavailable: [] });
  assert.equal((await latestChange({ kind: ["expense"], action: ["deleted"] }, "这笔"))?.change_id, "c1");
  assert.equal(await latestChange({ kind: ["expense"] }, "没有的"), null);
  answer = (_url, response) => json(response, { changes: [changeOf("c4", { kind: "todo", item: { label: "x", detail: null, todo: { todo_id: 7 } as never } })], next_before: null, unavailable: [] });
  assert.equal((await latestChange({ kind: ["todo"], action: ["deleted"] }, "7"))?.change_id, "c4");
});

test("都看的时候把认得的几类写明：要办的、盯着的、固定支出不写明服务端不给", () => {
  assert.deepEqual(changesOf(null, false), { kind: ["event", "reminder", "todo", "expense", "memory", "watch", "fixed_cost"] });
  assert.deepEqual(changesOf("todo", true), { kind: ["todo"], action: ["deleted"] });
});
