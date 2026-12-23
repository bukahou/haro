import assert from "node:assert/strict";
import type { ServerResponse } from "node:http";
import { after, beforeEach, test } from "node:test";

import type { ResearchTask } from "@/api/generated/model";

import { openBrowser } from "../testing/browser.ts";

const browser = await openBrowser();
const page = Object.assign(new EventTarget(), { visibilityState: "visible" });
Object.assign(globalThis, { document: page });
const { createElement } = await import("react");
const { render, wordsOf } = await import("../testing/render.ts");
const { useResearch, watchResearch } = await import("./research.ts");
const { ResearchActions, ResearchConditions, ResearchProgress } = await import("@/components/me/ResearchParts");
after(() => browser.close());

const offered = { available: true, reason: null };
const running = (label = "在读第 1 页", more: Partial<ResearchTask> = {}): ResearchTask => ({
  task_id: 7, question: "哪个好", status: "running", status_label: "在查", conclusion: null, sources: [], stop_reason: null, created_at: "2026-12-23T00:00:00Z",
  progress: { step: "以后加的一步", label, updated_at: "2026-12-23T00:00:00Z", refresh_after_seconds: 3 }, cancel: offered, add_condition: offered, conditions: [], source_list: [], ...more,
});
const done = (more: Partial<ResearchTask> = {}) => running("", { status: "done", status_label: "查完了", conclusion: "甲好", progress: null, cancel: null, add_condition: null, ...more });

let served: ResearchTask = running();
let reads = 0;
let offline = false;
let onPost: (response: ServerResponse, path: string, body: string) => void;
const json = (response: ServerResponse, body: unknown, status = 200) => void response.writeHead(status, { "Content-Type": "application/json" }).end(JSON.stringify(body));
const refuse = (response: ServerResponse, detail: string) => json(response, { code: "conflict", title: "Conflict", status: 409, detail }, 409);

// 假的钟（同 chat.test.ts）：一秒以上的由 pass 拨着走
const realSetTimeout = globalThis.setTimeout;
let clock = 0;
let waiting: { at: number; run: () => void }[] = [];
globalThis.setTimeout = ((run: () => void, millis = 0, ...parameters: unknown[]) => {
  if (millis < 1000 || parameters.length || millis === 30_000) return realSetTimeout(run, millis, ...(parameters as []));
  const timer = { at: clock + millis, run };
  waiting.push(timer);
  return timer;
}) as unknown as typeof setTimeout;
const realClearTimeout = globalThis.clearTimeout;
globalThis.clearTimeout = ((timer: never) => {
  waiting = waiting.filter((held) => held !== timer);
  if (!timer || !("run" in (timer as object))) realClearTimeout(timer);
}) as typeof clearTimeout;
const settle = () => new Promise((resolve) => realSetTimeout(resolve, 30));
async function pass(seconds: number) {
  for (const end = clock + seconds * 1000; clock < end; ) {
    clock += 1000;
    const due = waiting.filter((timer) => timer.at <= clock);
    waiting = waiting.filter((timer) => timer.at > clock);
    due.forEach((timer) => timer.run());
    if (due.length) await settle();
  }
}
const look = (visible: boolean) => {
  page.visibilityState = visible ? "visible" : "hidden";
  page.dispatchEvent(new Event("visibilitychange"));
};

beforeEach(() => {
  [clock, waiting, served, reads, offline] = [0, [], running(), 0, false];
  page.visibilityState = "visible";
  useResearch.setState({ tasks: {}, errors: {}, acting: {}, troubles: {} });
  browser.serve((request, body, response) => {
    if (request.method !== "GET") return onPost(response, request.url ?? "", body);
    reads++;
    if (offline) return void response.destroy();
    json(response, served);
  });
});
const task = () => useResearch.getState().tasks["7"]?.task;
const trouble = () => useResearch.getState().troubles["7"]?.trouble;

test("开着时按服务端说的隔几秒再读；看不见就停，回来马上读；查完不再读；走了就停", async () => {
  const stop = watchResearch(7);
  await settle();
  assert.equal(reads, 1);
  await pass(6);
  assert.equal(reads, 3);
  look(false);
  await pass(60);
  assert.equal(reads, 3);
  look(true);
  await settle();
  assert.equal(reads, 4);
  served = running("在写结论", { progress: { step: "writing", label: "在写结论", updated_at: "", refresh_after_seconds: 10 } });
  await pass(3);
  await pass(9);
  assert.deepEqual([reads, task()?.progress?.label], [5, "在写结论"]);
  served = done();
  await pass(1);
  await pass(60);
  look(true);
  await settle();
  assert.deepEqual([reads, task()?.conclusion], [6, "甲好"]);
  stop();
});

test("正在读的时候切走了：读完也不再接着读；先发的那次读后到，不盖掉后来读到的", async () => {
  const stop = watchResearch(7);
  look(false);
  await settle();
  await pass(60);
  assert.equal(reads, 1);
  stop();
  let late: ServerResponse | undefined;
  browser.serve((_request, _body, response) => void (late = response));
  const slow = useResearch.getState().read(7);
  await settle();
  browser.serve((_request, _body, response) => json(response, done()));
  await useResearch.getState().read(7);
  json(late!, running());
  await slow;
  assert.equal(task()?.status, "done");
});

test("没网时隔一会儿再试，写着上一次读到的；没写多久再读的也不会一直读；走了就不再读", async () => {
  served = running("", { progress: undefined });
  const stop = watchResearch(7);
  await settle();
  await pass(14);
  assert.equal(reads, 1);
  offline = true;
  await pass(1);
  assert.deepEqual([reads, task()?.status, !!useResearch.getState().errors["7"]], [2, "running", true]);
  offline = false;
  await pass(15);
  assert.deepEqual([reads, useResearch.getState().errors], [3, {}]);
  stop();
  await pass(60);
  assert.equal(reads, 3);
});

test("补一句条件：加上了；来不及的写服务端的原因、重新读；连点只发一次", async () => {
  const posts: string[] = [];
  onPost = (response, path, body) => {
    posts.push(path + body);
    json(response, running("在搜索", { conditions: ["便宜的"] }));
  };
  const { addCondition, read } = useResearch.getState();
  await read(7);
  assert.deepEqual(await Promise.all([addCondition(7, "便宜的"), addCondition(7, "便宜的")]), [true, false]);
  assert.deepEqual([posts, task()?.conditions], [['/api/v1/research/tasks/7/conditions{"text":"便宜的"}'], ["便宜的"]]);
  onPost = (response) => {
    served = running("在写结论", { add_condition: { available: false, reason: "已经在写结论了" } });
    refuse(response, "已经在写结论了，条件没有加上");
  };
  assert.equal(await addCondition(7, "轻的"), false);
  assert.deepEqual([trouble(), task()?.add_condition?.available], [{ kind: "problem", message: "已经在写结论了，条件没有加上" }, false]);
});

test("没收到回答的：重新读一次看做成没有；没网读不到就说不知道，连上了再说", async () => {
  const { addCondition, cancel, read } = useResearch.getState();
  served = running("", { conditions: ["便宜的"] });
  await read(7);
  onPost = (response) => {
    served = running("", { conditions: ["便宜的", "便宜的"] }); // 其实加上了（和以前补过的一样也认得出）
    response.destroy();
  };
  assert.equal(await addCondition(7, "便宜的"), true);
  assert.equal(trouble(), undefined);
  onPost = (response) => void response.destroy();
  assert.equal(await addCondition(7, "轻的"), false);
  assert.deepEqual(trouble(), { kind: "notDone" });
  offline = true;
  assert.equal(await cancel(7), false);
  assert.deepEqual(trouble(), { kind: "unsure" });
  offline = false;
  served = done({ status: "cancelled", conclusion: null });
  await read(7);
  assert.deepEqual([trouble(), task()?.status], [undefined, "cancelled"]);
});

test("取消：换成取消以后的样子；已经结束了的重新读，看它现在的样子", async () => {
  const { cancel, read } = useResearch.getState();
  await read(7);
  onPost = (response, path) => json(response, path.endsWith("/cancel") ? done({ status: "cancelled", status_label: "不查了", conclusion: null }) : null);
  assert.equal(await cancel(7), true);
  assert.equal(task()?.status_label, "不查了");
  served = done();
  onPost = (response) => refuse(response, "这个调查已经结束了");
  assert.equal(await cancel(7), false);
  assert.equal(task()?.status, "done");
});

const deeper = { to: "careful", label: "改成仔细查", note: "十几分钟，约 200 日元", available: true, reason: null };

test("换成仔细查：换好以后看新的；换不成的写原因、照现在的样子；没收到回答的重新看，换好了就不说", async () => {
  const asked: string[] = [];
  const careful = running("在搜", { depth: "careful", depth_label: "仔细查", estimate: "十几分钟，约 200 日元", change_depth: { ...deeper, to: "normal", label: "改成普通的查" } });
  const { changeDepth } = useResearch.getState();
  onPost = (response, path, body) => (asked.push(`${path} ${body}`), refuse(response, "难题这个月到上限了"));
  assert.equal(await changeDepth(7, "careful"), false);
  assert.deepEqual([asked, trouble(), task()?.depth], [['/api/v1/research/tasks/7/depth {"depth":"careful"}'], { kind: "problem", message: "难题这个月到上限了" }, undefined]);
  served = running("在读", { progress: { ...running().progress!, step: "下一步" } });
  await useResearch.getState().read(7);
  assert.equal(trouble(), undefined); // 查到下一步了，刚才那句不再写着
  onPost = (response) => (served = careful, json(response, careful));
  assert.equal(await changeDepth(7, "careful"), true);
  assert.deepEqual([trouble(), task()?.depth_label], [undefined, "仔细查"]);
  onPost = (response) => (served = running("在搜", { depth: "normal" }), void response.destroy());
  assert.equal(await changeDepth(7, "normal"), true);
  assert.deepEqual([trouble(), task()?.depth], [undefined, "normal"]);
});

const actions = (shown: ResearchTask) => render(createElement(ResearchActions, { task: shown, follow: "/chat/new?research=7" }));

test("画面：在查的写到哪一步，能补条件、能取消；来不及补的点不了；查完能接着问；旧服务端没有这些也不坏", () => {
  assert.equal(wordsOf(render(createElement(ResearchProgress, { task: running() }))), "在读第 1 页");
  assert.equal(wordsOf(actions(running())), "补一句条件 取消调查");
  assert.equal(wordsOf(render(createElement(ResearchProgress, { task: running("在比较", { status: "以后加的" as ResearchTask["status"] }) }))), "在比较");
  assert.equal(wordsOf(actions(running("", { change_depth: deeper }))), "补一句条件 改成仔细查 取消调查");
  assert.match(actions(running("", { change_depth: { ...deeper, available: false, reason: "到上限了" } })), /aria-disabled="true"[^>]*>.*改成仔细查/s);
  assert.equal(wordsOf(render(createElement(ResearchProgress, { task: running("在搜", { estimate: "约 3 分钟、约 10 日元" }) }))), "在搜 约 3 分钟、约 10 日元");
  assert.match(actions(running("", { add_condition: { available: false, reason: "来不及了" } })), /aria-disabled="true"[^>]*>.*补一句条件/s);
  assert.match(actions(done()), /href="\/chat\/new\?research=7".*接着问/s);
  assert.equal(actions(done({ status: "failed", conclusion: null })), "");
  assert.equal(render(createElement(ResearchProgress, { task: done() })), "");
  const old = running("", { progress: undefined, cancel: undefined, add_condition: undefined });
  assert.deepEqual([wordsOf(render(createElement(ResearchProgress, { task: old }))), actions(old)], ["还在查，查完 haro 会说一声", ""]);
  assert.equal(render(createElement(ResearchConditions, { conditions: undefined })), "");
  assert.equal(wordsOf(render(createElement(ResearchConditions, { conditions: ["便宜的"] }))), "补的条件 便宜的");
});
