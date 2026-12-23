import assert from "node:assert/strict";
import type { ServerResponse } from "node:http";
import { after, beforeEach, test } from "node:test";

import type { Outreach, OutreachItem, OutreachSettings } from "@/api/generated/model";

import { openBrowser } from "../testing/browser.ts";
import { itemOf } from "../testing/outreach.ts";

const browser = await openBrowser();
const { useSession } = await import("../auth/session.ts");
const { useAccount } = await import("./account.ts");
const { forgetSeenList, joinedLists, useOutreach } = await import("./outreach.ts");
const { useOutreachSettings } = await import("./outreachSettings.ts");
after(() => browser.close());

let items: OutreachItem[] = []; // 服务端存着的，新的在前
let handed: string[][] = []; // 交来的「看过了」，一个请求一批
let asked: string[] = []; // 读清单的请求带的参数
let offline = false;
let overviews = 0;
let onAcknowledge: (id: string, response: ServerResponse) => void;

const json = (response: ServerResponse, body: unknown, status = 200) => void response.writeHead(status, { "Content-Type": "application/json" }).end(JSON.stringify(body));
const change = (id: string, more: Partial<Outreach>) => (items = items.map((item) => (item.outreach.outreach_id === id ? { ...item, outreach: { ...item.outreach, ...more } } : item)));
const unconfirmed = { important: true, answer: "unconfirmed", answer_label: "没确认", can_acknowledge: true };
const acknowledged = { answer: "acknowledged", answer_label: "应过了", can_acknowledge: false, seen: true };

// 假的钟：半秒以上的 setTimeout 由 pass 拨着走；短的、fetch 自己的超时（带着参数的）照常
const realSetTimeout = globalThis.setTimeout;
let waiting: { at: number; run: () => void; id: number }[] = [];
let [clock, timers] = [0, 0];
globalThis.setTimeout = ((run: () => void, millis = 0, ...parameters: unknown[]) => {
  if (millis < 500 || parameters.length) return realSetTimeout(run, millis, ...(parameters as []));
  waiting.push({ at: clock + millis, run, id: ++timers });
  return timers;
}) as unknown as typeof setTimeout;
const realClearTimeout = globalThis.clearTimeout;
globalThis.clearTimeout = ((timer: unknown) => (typeof timer === "number" ? void (waiting = waiting.filter(({ id }) => id !== timer)) : realClearTimeout(timer as never))) as typeof clearTimeout;
async function pass(millis: number) {
  clock += millis;
  const due = waiting.filter((timer) => timer.at <= clock);
  waiting = waiting.filter((timer) => timer.at > clock);
  due.forEach((timer) => timer.run());
  await new Promise((resolve) => realSetTimeout(resolve, 80));
}

beforeEach(() => {
  useSession.getState().signIn({ accessToken: "a", refreshToken: "r" });
  [items, handed, asked, offline, overviews] = [[], [], [], false, 0];
  useOutreach.setState({ known: {}, acting: {}, troubles: {}, lists: {}, errors: {} });
  browser.serve((request, body, response) => {
    const { pathname, search, searchParams: query } = new URL(request.url ?? "", "http://x");
    if (offline) return void response.destroy();
    if (pathname.endsWith("/me/overview")) return json(response, { outreach: { unseen: ++overviews, unconfirmed: 0 } });
    if (pathname.endsWith("/outreach/seen")) {
      const ids = (JSON.parse(body) as { outreach_ids: string[] }).outreach_ids;
      handed.push(ids);
      ids.forEach((id) => change(id, { seen: true }));
      return json(response, { unseen: 0, unconfirmed: 0 });
    }
    if (pathname.endsWith("/acknowledge")) return onAcknowledge(decodeURIComponent(pathname.split("/").at(-2) ?? ""), response);
    asked.push(search);
    const matched = items.filter(
      ({ seq, outreach }) => seq < Number(query.get("before") ?? Infinity) && (!query.has("unseen") || !outreach.seen) && (!query.has("unconfirmed") || outreach.answer === "unconfirmed"),
    );
    const page = matched.slice(0, 3); // 一页三条
    json(response, { items: page, next_before: matched.length > 3 ? page[2].seq : null });
  });
});

const { load, loadOlder, saw, acknowledge } = useOutreach.getState();
const listed = (view: "all" | "unseen" | "unconfirmed") => useOutreach.getState().lists[view]?.items.map((item) => item.seq);
const known = (id: string) => useOutreach.getState().known[id]?.outreach;

test("看过的攒一批交：接连看到几条只有一个请求，交完就算看过、侧栏上的数重新读；同一条不重复交", async () => {
  items = [itemOf(3), itemOf(2), itemOf(1)];
  await load("all");
  ["o3", "o2", "o3", "o1"].forEach(saw);
  assert.equal(handed.length, 0);
  await pass(1000);
  assert.deepEqual(handed, [["o3", "o2", "o1"]]);
  assert.deepEqual([known("o2").seen, overviews, useAccount.getState().overview?.outreach?.unseen], [true, 1, 1]);
  await pass(60_000);
  assert.equal(handed.length, 1);
  saw("简报"); // 清单里没有的一条（今天的简报摆在最上面）：交过了，再看到不再交
  await pass(1000);
  saw("简报");
  await pass(1000);
  assert.deepEqual(handed.slice(1), [["简报"]]);
});

test("看过的太多就分几批，一批最多 100 条；没有网络的过一会儿再交，不丢", async () => {
  offline = true;
  for (let index = 0; index < 130; index++) saw(`x${index}`);
  await pass(1000);
  assert.equal(handed.length, 0);
  offline = false;
  await pass(15_000);
  await pass(1000);
  assert.deepEqual(handed.map((ids) => ids.length), [100, 30]);
});

test("没确认的用服务端的筛选取；点「知道了」以后不再摆在最上面，状态照服务端说的；别处已经应过的也一样", async () => {
  items = [itemOf(4), itemOf(3, unconfirmed), itemOf(2, { seen: true }), itemOf(1, { ...unconfirmed, seen: true })];
  await Promise.all([load("unconfirmed"), load("all")]);
  assert.deepEqual(asked.sort(), ["", "?unconfirmed=true"]);
  assert.deepEqual(listed("unconfirmed"), [3, 1]);
  onAcknowledge = (id, response) => {
    change(id, acknowledged);
    json(response, { outreach: items.find((item) => item.outreach.outreach_id === id)?.outreach, unseen: 1, unconfirmed: 1 });
  };
  await Promise.all([acknowledge("o1"), acknowledge("o1")]); // 连点两下
  assert.deepEqual([listed("unconfirmed"), known("o1").answer_label, useOutreach.getState().acting], [[3], "应过了", {}]);
  change("o3", acknowledged); // 在家里应过了，这边还不知道
  assert.equal(known("o3").can_acknowledge, true);
  await acknowledge("o3");
  assert.deepEqual([listed("unconfirmed"), known("o3").can_acknowledge], [[], false]);
});

test("「知道了」没做成：写明原因、还能再点；先发的读后到时不会变回没应的样子", async () => {
  items = [itemOf(1, unconfirmed)];
  await load("all");
  const before = known("o1");
  offline = true;
  await acknowledge("o1");
  assert.match(useOutreach.getState().troubles.o1, /没收到|网络|连/);
  assert.equal(known("o1").can_acknowledge, true);
  offline = false;
  onAcknowledge = (_id, response) => json(response, { code: "not_found", title: "Not Found", status: 404, detail: "没有这一条" }, 404);
  await acknowledge("o1");
  assert.equal(useOutreach.getState().troubles.o1, "没有这一条");
  onAcknowledge = (_id, response) => json(response, { outreach: { ...before, ...acknowledged }, unseen: 0, unconfirmed: 0 });
  await acknowledge("o1");
  assert.deepEqual([known("o1").answer, useOutreach.getState().troubles], ["acknowledged", {}]);
  useOutreach.getState().learn([before], 1); // 很早发出去的那次读，这时才回来
  assert.equal(known("o1").answer, "acknowledged");
});

test("往前翻接在后面；重新读最新的一页，翻出来的留着；只看没看过的，看着看着都看过了也不从眼前消失，离开再来才没有", async () => {
  items = [5, 4, 3, 2, 1].map((seq) => itemOf(seq));
  await load("unseen");
  await loadOlder("unseen");
  assert.deepEqual([listed("unseen"), useOutreach.getState().lists.unseen?.nextBefore], [[5, 4, 3, 2, 1], null]);
  items = [itemOf(6), ...items].map((item) => (item.seq < 6 ? { ...item, outreach: { ...item.outreach, seen: true } } : item));
  await load("unseen");
  assert.deepEqual(listed("unseen"), [6, 5, 4, 3, 2, 1]);
  forgetSeenList();
  await load("unseen");
  assert.deepEqual(listed("unseen"), [6]);
});

test("重新读到的一页怎么并：盖住的那一段以它为准，中间隔着没读到的就只留新的一页", () => {
  const held = { items: [itemOf(5), itemOf(4), itemOf(3), itemOf(2)], nextBefore: 2, read: 1 };
  const joined = (page: OutreachItem[], next: number | null, keepGone = false) => {
    const list = joinedLists(held, { items: page, next_before: next }, 2, keepGone);
    return [list.items.map((item) => item.seq), list.nextBefore];
  };
  assert.deepEqual(joined([itemOf(6), itemOf(5), itemOf(3)], 3), [[6, 5, 3, 2], 2]); // 4 不符合了
  assert.deepEqual(joined([itemOf(6), itemOf(5), itemOf(3)], 3, true), [[6, 5, 4, 3, 2], 2]);
  assert.deepEqual(joined([itemOf(5)], null), [[5], null]); // 一共就这些
  assert.deepEqual(joined([itemOf(20), itemOf(19), itemOf(18)], 18), [[20, 19, 18], 18]);
  assert.deepEqual(joinedLists(undefined, { items: [itemOf(1)], next_before: null }, 2, false).items.length, 1);
});

test("怎么找你：只交改的那一项；两次改的回答先后颠倒，以后发的为准", async () => {
  const settingsOf = (label: string) => ({ quiet_hours: { label }, kinds: [], todo_nag_note: null }) as unknown as OutreachSettings;
  const bodies: unknown[] = [];
  let late: (() => void) | null = null;
  browser.serve((_request, body, response) => {
    bodies.push(JSON.parse(body));
    if (late) return json(response, settingsOf("两样都改了"));
    late = () => json(response, settingsOf("只改了第一样"));
  });
  const first = useOutreachSettings.getState().change({ quiet_hours: { enabled: false } });
  while (!late) await new Promise((resolve) => realSetTimeout(resolve, 5));
  await useOutreachSettings.getState().change({ kinds: [{ kind: "todo", route: "app" }] });
  (late as () => void)();
  await first;
  assert.deepEqual(bodies, [{ quiet_hours: { enabled: false } }, { kinds: [{ kind: "todo", route: "app" }] }]);
  assert.equal(useOutreachSettings.getState().settings?.quiet_hours.label, "两样都改了");
});
