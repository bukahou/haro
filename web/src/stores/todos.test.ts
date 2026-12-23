import assert from "node:assert/strict";
import type { ServerResponse } from "node:http";
import { after, beforeEach, test } from "node:test";

import type { Todo, TodoGroup, TodoPage } from "@/api/generated/model";

import { openBrowser } from "../testing/browser.ts";

const browser = await openBrowser();
const { useSession } = await import("../auth/session.ts");
const { useChanges } = await import("./changes.ts");
const { settleMillis, useTodos, withFirstPage } = await import("./todos.ts");
after(() => browser.close());

const todoOf = (id: number, more: Partial<Todo> = {}): Todo => ({
  todo_id: id, title: `第 ${id} 件`, notes: "", due: { date: "2026-12-23" }, due_label: "今天", due_date_label: "12月23日", rrule: null, repeat_label: null,
  standing: "today", done_at: null, done_label: null, can_toggle: true, toggle_note: null, created_at: "2026-12-20T00:00:00Z", updated_at: "2026-12-20T00:00:00Z", ...more,
});
const doneOf = (id: number, at = "2026-12-23T03:00:00Z", more: Partial<Todo> = {}) =>
  todoOf(id, { standing: "done", due_label: null, done_at: at, done_label: "12月23日 12:00 办完", ...more });
const pageOf = (groups: [string, Todo[]][], next: string | null = null): TodoPage => ({
  groups: groups.map(([standing, todos]): TodoGroup => ({ standing, label: standing, count: todos.length, todos })), today: "2026-12-23", next_before: next,
});

// 假的钟：Date.now 和一秒以上的 setTimeout 由 pass 拨着走；短的（本机的请求）照常
const realSetTimeout = globalThis.setTimeout;
const realClearTimeout = globalThis.clearTimeout;
let clock = 1_800_000_000_000;
let timers: { at: number; run: () => void }[] = [];
Date.now = () => clock;
globalThis.setTimeout = ((run: () => void, millis = 0, ...parameters: unknown[]) => {
  if (millis < 1000 || parameters.length) return realSetTimeout(run, millis, ...(parameters as []));
  const timer = { at: clock + millis, run };
  timers.push(timer);
  return timer;
}) as unknown as typeof setTimeout;
globalThis.clearTimeout = ((timer: never) => {
  timers = timers.filter((other) => other !== timer);
  if (!(timer as { run?: unknown } | undefined)?.run) realClearTimeout(timer);
}) as typeof clearTimeout;
const quiet = () => new Promise((resolve) => realSetTimeout(resolve, 30)); // 等本机的请求都有结果
async function pass(millis: number) {
  clock += millis;
  const due = timers.filter((timer) => timer.at <= clock);
  timers = timers.filter((timer) => timer.at > clock);
  due.forEach((timer) => timer.run());
  await quiet();
}

const json = (response: ServerResponse, body: unknown) => void response.writeHead(200, { "Content-Type": "application/json" }).end(JSON.stringify(body));
const refuse = (response: ServerResponse, status: number, detail: string) =>
  void response.writeHead(status, { "Content-Type": "application/problem+json" }).end(JSON.stringify({ code: "conflict", title: "Conflict", status, detail }));
const cut = (response: ServerResponse) => void response.destroy();

let asked: string[] = [];
let overviews = 0;
let answer: (path: string, response: ServerResponse) => void;
let view: "open" | "done" = "open"; // 现在开着哪一页
// 像页面那样：有东西改了（touched）就重新读开着的这一份
let touched = 0;
useChanges.subscribe((state) => {
  if (state.touched === touched) return;
  touched = state.touched;
  void useTodos.getState().load(view);
});

beforeEach(async () => {
  await pass(60_000); // 上一个测试剩下的
  [asked, overviews, timers, view] = [[], 0, [], "open"];
  useSession.getState().signIn({ accessToken: "a", refreshToken: "r" });
  useTodos.setState({ pages: { open: null, done: null }, errors: { open: null, done: null }, acting: {}, troubles: {}, loadingOlder: false });
  browser.serve((request, _body, response) => {
    const url = decodeURIComponent(request.url ?? "").replace("/api/v1", "");
    if (url.startsWith("/me/overview")) return (overviews++, json(response, {}));
    asked.push(`${request.method} ${url}`);
    answer(url, response);
  });
});

const store = () => useTodos.getState();
// 画面上现在是什么：每一组里的编号，办完的前面带 ✓
const drawn = (which: "open" | "done" = "open") =>
  store().pages[which]?.groups.map((group) => `${group.standing}:${group.todos.map((todo) => (todo.done_at ? "✓" : "") + todo.todo_id).join(",")}`);
const openList = "GET /todos?state=open";

test("打勾：回答之前先画上；做完了留在原来的位置，停手以后才重新读，下一次在服务端放的那一组里", async () => {
  const next = todoOf(9, { standing: "later", due_label: "下周三" });
  let list = pageOf([["overdue", [todoOf(1)]], ["today", [todoOf(2), todoOf(3)]]]);
  answer = (url, response) => (url.endsWith("/complete") ? json(response, { todo: doneOf(2), next, message: "办完了，下一次是下周三" }) : json(response, list));
  await store().load("open");
  const ticking = store().tap(todoOf(2));
  assert.deepEqual(store().acting, { 2: "complete" });
  list = pageOf([["overdue", [todoOf(1)]], ["today", [todoOf(3)]], ["later", [next]]]);
  assert.equal((await ticking)?.message, "办完了，下一次是下周三");
  await quiet();
  assert.deepEqual(drawn(), ["overdue:1", "today:✓2,3"]);
  assert.deepEqual([asked, overviews], [[openList, "POST /todos/2/complete"], 1]); // 侧栏上的数马上重新读，列表还没有
  await pass(settleMillis);
  assert.deepEqual(drawn(), ["overdue:1", "today:3", "later:9"]);
  assert.equal(asked.filter((line) => line === openList).length, 2);
});

test("一件接一件地打勾：每打一个都重新等，中间不重新读", async () => {
  const done = new Set<number>();
  answer = (url, response) => {
    const id = Number(url.split("/")[2]);
    if (url.endsWith("/complete")) return (done.add(id), json(response, { todo: doneOf(id), next: null, message: "办完了" }));
    json(response, pageOf([["today", [1, 2, 3].filter((other) => !done.has(other)).map((other) => todoOf(other))]]));
  };
  await store().load("open");
  await store().tap(todoOf(1));
  await pass(settleMillis - 500);
  await store().tap(todoOf(2));
  await pass(settleMillis - 500);
  assert.deepEqual(drawn(), ["today:✓1,✓2,3"]);
  await pass(500);
  assert.deepEqual(drawn(), ["today:3"]);
});

test("手快点了两下：只打一次勾，不会打了又取消；过一会儿再点才是取消", async () => {
  answer = (url, response) =>
    json(response, url.endsWith("/complete") ? { todo: doneOf(1), next: null, message: "办完了" } : url.endsWith("/reopen") ? todoOf(1) : pageOf([["today", [todoOf(1)]]]));
  await store().load("open");
  await Promise.all([store().tap(todoOf(1)), store().tap(todoOf(1))]);
  await store().tap(doneOf(1)); // 第一下已经做完了，第二下才到
  assert.deepEqual(asked.filter((line) => line.startsWith("POST")), ["POST /todos/1/complete"]);
  clock += 600;
  assert.equal((await store().tap(doneOf(1)))?.todo.done_at, null);
  assert.deepEqual(asked.filter((line) => line.startsWith("POST")), ["POST /todos/1/complete", "POST /todos/1/reopen"]);
  assert.deepEqual(drawn(), ["today:1"]);
});

test("服务端答得慢，等的时候又点：不再打一次", async () => {
  answer = (url, response) =>
    url.endsWith("/complete") ? void realSetTimeout(() => json(response, { todo: doneOf(1), next: null, message: "办完了" }), 40) : json(response, pageOf([["today", [todoOf(1)]]]));
  await store().load("open");
  const ticking = store().tap(todoOf(1));
  clock += 5000;
  assert.equal(await store().tap(todoOf(1)), null);
  assert.ok(await ticking);
  assert.equal(asked.filter((line) => line.startsWith("POST")).length, 1);
});

test("409：写服务端给的原因，列表马上重新读", async () => {
  let list = pageOf([["today", [todoOf(1), todoOf(2)]]]);
  answer = (url, response) => (url.endsWith("/complete") ? refuse(response, 409, "这一件已经办完了") : json(response, list));
  await store().load("open");
  list = pageOf([["today", [todoOf(2)]]]); // 在家里已经打过勾了
  assert.equal(await store().tap(todoOf(1)), null);
  await quiet();
  assert.deepEqual(store().troubles[1], { step: "complete", trouble: { kind: "problem", message: "这一件已经办完了" } });
  assert.deepEqual([drawn(), store().acting], [["today:2"], {}]);
});

test("没收到回答：查一查，做成了就算做成；没做成的说可以再点", async () => {
  let finished = true;
  answer = (url, response) => {
    if (url.endsWith("/complete")) return cut(response);
    json(response, url === "/todos/1" ? (finished ? doneOf(1) : todoOf(1)) : pageOf([["today", [todoOf(1)]]]));
  };
  await store().load("open");
  assert.equal((await store().tap(todoOf(1)))?.message, "12月23日 12:00 办完");
  assert.deepEqual([drawn(), store().troubles], [["today:✓1"], {}]);
  await pass(settleMillis);
  finished = false;
  assert.equal(await store().tap(todoOf(1)), null);
  assert.equal(store().troubles[1].trouble.kind, "notDone");
});

test("断网了：说不知道做成没有、列出来的留着；有网以后读到列表就知道了", async () => {
  let offline = false;
  let list = pageOf([["today", [todoOf(1), todoOf(2)]]]);
  answer = (url, response) => (offline || url.endsWith("/complete") ? cut(response) : json(response, url === "/todos/2" ? todoOf(2) : list));
  await store().load("open");
  offline = true;
  await store().tap(todoOf(1));
  await store().tap(todoOf(2));
  await quiet();
  assert.deepEqual([store().troubles[1].trouble.kind, store().troubles[2].trouble.kind], ["unsure", "unsure"]);
  assert.deepEqual([drawn(), store().errors.open], [["today:1,2"], "连接断了，没收到回答"]);
  offline = false;
  await store().recheck(2); // 点了「看看现在怎样」
  assert.equal(store().troubles[2].trouble.kind, "notDone");
  list = pageOf([["today", [todoOf(2)]]]); // 第 1 件其实做成了
  await store().load("open");
  assert.deepEqual([Object.keys(store().troubles), store().errors.open], [["2"], null]);
});

test("打勾之前发出去的读，回来晚了也不会把勾变回去", async () => {
  const late: ServerResponse[] = [];
  let holding = false;
  answer = (url, response) => {
    if (url.endsWith("/complete")) return json(response, { todo: doneOf(1), next: null, message: "办完了" });
    if (holding) return void late.push(response);
    json(response, pageOf([["today", [todoOf(1)]]]));
  };
  await store().load("open");
  holding = true;
  const reading = store().load("open");
  await quiet();
  await store().tap(todoOf(1));
  json(late[0], pageOf([["today", [todoOf(1)]]]));
  await reading;
  assert.deepEqual(drawn(), ["today:✓1"]);
});

test("撤销：变回没办的，马上重新读，出来的下一次从列表里去掉；下一次改过的撤销不了，写原因", async () => {
  const next = todoOf(9, { standing: "later" });
  let list = pageOf([["today", [todoOf(3)]], ["later", [next]]]);
  answer = (url, response) => (url.endsWith("/reopen") ? json(response, todoOf(2)) : json(response, list));
  await store().load("open");
  list = pageOf([["today", [todoOf(2), todoOf(3)]]]);
  assert.equal((await store().reopen(2))?.todo.done_at, null);
  await quiet();
  assert.deepEqual(drawn(), ["today:2,3"]);
  answer = (url, response) => (url.endsWith("/reopen") ? refuse(response, 409, "打勾以后出来的下一次已经改过了") : json(response, list));
  assert.equal(await store().reopen(2), null);
  assert.deepEqual(store().troubles[2].trouble, { kind: "problem", message: "打勾以后出来的下一次已经改过了" });
});

test("办完的：往前翻只读一次、不列两遍；在这里取消打勾的去掉，翻出来的留着", async () => {
  view = "done";
  const at = (id: number) => `2026-12-23T03:00:0${id}Z`;
  let first = pageOf([["done", [doneOf(5, at(5)), doneOf(4, at(4))]]], "c4");
  answer = (url, response) => {
    if (url.endsWith("/reopen")) return json(response, todoOf(4));
    json(response, url.includes("before=") ? pageOf([["done", [doneOf(4, at(4)), doneOf(3, at(3)), doneOf(2, at(2))]]]) : first);
  };
  await store().load("done");
  await Promise.all([store().loadOlder(), store().loadOlder()]);
  assert.deepEqual(asked, ["GET /todos?state=done", "GET /todos?state=done&before=c4"]);
  assert.deepEqual([drawn("done"), store().pages.done?.next_before], [["done:✓5,✓4,✓3,✓2"], null]);
  first = pageOf([["done", [doneOf(5, at(5)), doneOf(3, at(3))]]], "c3");
  await store().tap(doneOf(4, at(4)));
  await quiet();
  assert.deepEqual([drawn("done"), store().pages.done?.next_before], [["done:✓5,✓3,✓2"], null]);
  await store().loadOlder(); // 到头了
  assert.equal(asked.filter((line) => line.includes("before=")).length, 1);
});

test("办完的重新读到的第一页和手上的接不上：只留这一页，接着往前翻", () => {
  const held = pageOf([["done", [doneOf(5), doneOf(4)]]], "c4");
  const apart = pageOf([["done", [doneOf(9), doneOf(8)]]], "c8");
  assert.equal(withFirstPage(held, apart), apart);
  assert.equal(withFirstPage(null, apart), apart);
  const all = pageOf([["done", [doneOf(5)]]]); // 一页就给全了：手上多出来的（取消了、删了）不留
  assert.equal(withFirstPage(held, all), all);
  const empty = pageOf([]);
  assert.equal(withFirstPage(held, empty), empty);
});
