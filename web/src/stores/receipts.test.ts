import assert from "node:assert/strict";
import type { ServerResponse } from "node:http";
import { after, beforeEach, test } from "node:test";

import type { Change, Receipt } from "@/api/generated/model";

import { openBrowser } from "../testing/browser.ts";

const browser = await openBrowser();
const { useSession } = await import("../auth/session.ts");
const { nextRead, useChanges } = await import("./changes.ts");
const { useReceipts, watchReceipt } = await import("./receipts.ts");
after(() => browser.close());

const change = (undo: Partial<Change["undo"]>) => ({ change_id: "c1", title: "小票自动入账", kind: "expense", undo: { available: false, redo_available: false, reason: null, ...undo } }) as Change;
const receiptOf = (more: Partial<Receipt> = {}): Receipt => ({
  receipt_id: "r1", images: ["i1"], status: "parsing", created_at: "2026-12-23T00:00:00Z", revision: 1, title: "在读小票", detail: null, notes: [], refresh_after_seconds: 3,
  reconciliation: null, matches: [], fixed_cost_matches: [], filing: null, ...more,
});
const filed = (undo: Partial<Change["undo"]> = { available: true }) =>
  receiptOf({ status: "confirmed", title: "读得准，已经入账", refresh_after_seconds: null, expense_id: "e1", filing: { filed_by: "auto", merged: false, label: "读得准，已经入账", undo_label: "撤销", change: change(undo) } });
const ready = (more: Partial<Receipt> = {}) => receiptOf({ status: "ready", title: "小票等你核对", refresh_after_seconds: null, ...more });

let now: Receipt | null; // 服务端现在的样子；null = 不在了
let offline = false;
let asked: string[] = [];
let reading: Promise<void>[] = []; // 正在读的几次（见 settle）
const json = (response: ServerResponse, body: unknown, status = 200) => void response.writeHead(status, { "Content-Type": "application/json" }).end(JSON.stringify(body));

// 假的钟：隔几秒再取的由测试拨（axios 自己的 30 秒超时照常）
const requestMillis = 30_000;
let waiting: { millis: number; run: () => void }[] = [];
const realSetTimeout = globalThis.setTimeout;
globalThis.setTimeout = ((run: () => void, millis = 0, ...parameters: unknown[]) => {
  if (millis < 1000 || millis === requestMillis || parameters.length) return realSetTimeout(run, millis, ...(parameters as []));
  waiting.push({ millis, run });
  return undefined;
}) as unknown as typeof setTimeout;
const page = { visibilityState: "visible", addEventListener: (_: string, run: () => void) => void (page.shown = run), removeEventListener: () => undefined, shown: () => undefined as void };
Object.assign(globalThis, { document: page });

beforeEach(() => {
  [now, offline, asked, waiting, reading] = [receiptOf(), false, [], [], []];
  page.visibilityState = "visible";
  useReceipts.setState({ known: {}, errors: {}, resubmitted: {}, undone: {}, finished: [] });
  useChanges.setState({ known: {}, troubles: {}, acting: {}, touched: 0 });
  useSession.getState().signIn({ accessToken: "a", refreshToken: "r" });
  browser.serve((request, _body, response) => {
    asked.push(`${request.method} ${request.url?.replace("/api/v1/", "")}`);
    if (offline) return void response.destroy();
    if (request.url?.includes("/changes/")) {
      now = request.url.endsWith("/undo") ? ready({ notes: ["你撤销过这一张"] }) : filed();
      return json(response, request.url.endsWith("/undo") ? change({ redo_available: true }) : change({ available: true }));
    }
    if (request.url?.includes("/receipts/")) return now ? json(response, now) : json(response, { code: "not_found", title: "x", status: 404, detail: "没有这张小票" }, 404);
    json(response, {});
  });
});

const store = () => useReceipts.getState();
const reads = () => asked.filter((path) => path === "GET receipts/r1").length;
// 发出去的几次读都走完、该排下一次的也排好了（请求自己有 30 秒的上限）：不等固定的时间，机器忙的时候一次请求要多久说不准
const { read } = useReceipts.getState();
useReceipts.setState({
  read: (receiptId) => {
    const done = read(receiptId);
    reading.push(done);
    return done;
  },
});
const settle = async () => {
  while (reading.length) await Promise.all(reading.splice(0));
  await new Promise((resolve) => setImmediate(resolve));
};
const tick = async () => {
  waiting.splice(0).forEach((timer) => timer.run());
  await settle();
};

test("在读的照服务端说的隔几秒再取；读完入了账就停，开着的账目跟着重新读，记账页据此说一声", async () => {
  const stop = watchReceipt("r1");
  await settle();
  assert.deepEqual([reads(), waiting.map((timer) => timer.millis)], [1, [3000]]);
  now = filed();
  await tick();
  assert.deepEqual([reads(), waiting.length, store().finished, useChanges.getState().touched], [2, 0, ["r1"], 1]);
  assert.equal(useChanges.getState().known.c1.change.undo.available, true);
  store().dismiss("r1");
  assert.deepEqual(store().finished, []);
  stop();
});

test("看不见时不取，回来马上取一次；一直读不到的越隔越久；不在了就不再取", async () => {
  store().learn([receiptOf()], nextRead());
  const stop = watchReceipt("r1");
  assert.deepEqual([reads(), waiting.length], [0, 1]); // 手上有的不急着取
  page.visibilityState = "hidden";
  page.shown(); // 浏览器报的 visibilitychange
  await tick();
  assert.deepEqual([reads(), waiting.length], [1, 0]); // 假的钟不能取消，到点的那次读完就不再排
  page.visibilityState = "visible";
  offline = true;
  page.shown();
  await settle();
  const first = waiting[0].millis;
  await tick();
  assert.ok(waiting[0].millis > first, `${waiting[0].millis} 应比 ${first} 久`);
  [offline, now] = [false, null];
  await tick();
  assert.deepEqual([store().errors.r1.gone, waiting.length], [true, 0]);
  stop();
});

test("撤销入账：小票回到等核对，记得是哪次改动，后悔了能找回；找回以后不再提", async () => {
  store().learn([filed()], nextRead());
  await store().undo(filed());
  assert.deepEqual([store().known.r1.receipt.status, store().undone], ["ready", { r1: "c1" }]);
  await store().redo("r1");
  assert.deepEqual([store().known.r1.receipt.status, store().undone], ["confirmed", {}]);
});

test("不在了（在别处作废了）：手上的那份不算了，不再去取，记账页也不提；又有了（恢复）就照新的", async () => {
  store().learn([receiptOf()], nextRead());
  store().learn([filed()], nextRead());
  store().forget("r1", "这张小票已经不在了");
  assert.deepEqual([store().known, store().errors.r1.message, store().finished], [{}, "这张小票已经不在了", []]);
  const stop = watchReceipt("r1");
  await settle();
  assert.equal(reads(), 0);
  stop();
  store().learn([ready()], nextRead());
  assert.deepEqual([store().known.r1.receipt.status, store().errors], ["ready", {}]);
});

test("交过的记着；先发的读后到不要，不会把读好的盖回在读", () => {
  const early = nextRead();
  store().learn([filed()], nextRead());
  store().learn([receiptOf()], early);
  assert.equal(store().known.r1.receipt.status, "confirmed");
  store().learn([{ ...filed(), resubmitted: true }], nextRead());
  store().learn([filed()], nextRead());
  assert.deepEqual([store().resubmitted, store().finished], [{ r1: true }, []]); // 没看着它从在读变过来的，不说「刚入账」
});
