import assert from "node:assert/strict";
import type { ServerResponse } from "node:http";
import { after, beforeEach, test } from "node:test";

import type { MemoryItem } from "@/api/generated/model";

import { openBrowser } from "../testing/browser.ts";
import { itemOf, pageOf } from "../testing/memory.ts";
import { until } from "../testing/until.ts";

const browser = await openBrowser();
const { useSession } = await import("../auth/session.ts");
const { autoKey, itemsOf, useMemory } = await import("./memory.ts");
const { useChanges } = await import("./changes.ts");
after(() => browser.close());

// 假服务端：记着哪几条；reply 不为空时由它回答（出错、断线）
let items: MemoryItem[] = [];
let auto = true;
let asked: string[] = [];
let reply: ((response: ServerResponse, done: () => void) => void) | null = null;
const answer = (response: ServerResponse, status: number, body: unknown) => void response.writeHead(status, { "Content-Type": status < 400 ? "application/json" : "application/problem+json" }).end(JSON.stringify(body));
const page = () => pageOf(items, { auto: { enabled: auto, title: "haro 自己记", note: auto ? "开着" : "关着" } });
const cut = (response: ServerResponse, done?: () => void) => {
  done?.(); // 做了，只是回答没到
  response.destroy();
};
beforeEach(() => {
  useSession.getState().signIn({ accessToken: "a", refreshToken: "r" });
  useMemory.setState({ page: null, error: null, acting: {} });
  [items, auto, asked, reply] = [[itemOf("不吃香菜"), itemOf("怕冷", { is_new: true })], true, [], null];
  browser.serve((request, body, response) => {
    const url = decodeURIComponent(request.url ?? "");
    if (request.method !== "GET") asked.push(`${request.method} ${url} ${body}`);
    if (request.method === "GET") return answer(response, 200, url === "/api/v1/memory" ? page() : {});
    const found = items.find((item) => url.includes(item.item_id));
    const act = () => {
      if (request.method === "DELETE") items = items.map((item) => (item === found ? { ...item, removed_at: "2026-12-24T00:00:00Z" } : item));
      if (url.endsWith("/restore")) items = items.map((item) => (item === found ? { ...item, removed_at: null } : item));
      if (request.method === "PATCH" && found) items = items.map((item) => (item === found ? { ...item, ...(JSON.parse(body) as object) } : item));
      if (url.endsWith("/settings")) auto = (JSON.parse(body) as { auto: boolean }).auto;
      if (url.endsWith("/seen")) items = items.map((item) => ({ ...item, is_new: item.is_new && !body.includes(item.item_id) }));
    };
    if (reply) return reply(response, act);
    if (!found && url.includes("/items/")) return answer(response, 404, { status: 404, code: "not_found", detail: "没有找到" });
    act();
    if (request.method === "DELETE") return void response.writeHead(204).end();
    answer(response, 200, url.endsWith("/seen") ? { unseen: items.filter((item) => item.is_new).length } : url.endsWith("/settings") ? page().auto : items.find((item) => item.item_id === found?.item_id));
  });
});

const texts = () => itemsOf(useMemory.getState().page ?? pageOf([])).map((item) => item.text);

test("去掉、找回、改：做完说一声，开着的几处重新读；连点两下只做一次", async () => {
  const store = useMemory.getState();
  await store.load();
  assert.deepEqual(texts(), ["不吃香菜", "怕冷"]);
  const before = useChanges.getState().touched;
  const [first, second] = await Promise.all([store.remove("不吃香菜"), store.remove("不吃香菜")]);
  assert.deepEqual([first, second.message, asked.length], [{ item: null }, "", 1]);
  assert.ok(useChanges.getState().touched > before);
  assert.equal((await store.restore("不吃香菜")).item?.removed_at, null);
  assert.equal((await store.edit(items[0], { text: "不吃香菜和芹菜", group: "you" })).item?.group, "you");
  assert.equal(asked.at(-1), 'PATCH /api/v1/memory/items/不吃香菜 {"text":"不吃香菜和芹菜","group":"you"}');
  await store.load();
  assert.deepEqual([texts(), useMemory.getState().acting], [["不吃香菜和芹菜", "怕冷"], {}]);
});

test("没收到回答：重新读一次，其实做成了的照做成了算；没做成的写明断了", async () => {
  const store = useMemory.getState();
  reply = cut;
  assert.deepEqual(await store.remove("不吃香菜"), { item: null });
  assert.equal((await store.edit(items[1], { carry: "usual" })).item?.carry, "usual");
  assert.equal((await store.restore("不吃香菜")).item?.item_id, "不吃香菜");
  reply = (response) => cut(response);
  const failed = await store.remove("不吃香菜");
  assert.match(failed.message ?? "", /连接断了/);
  assert.match((await store.edit(items[1], { text: "不怕冷" })).message ?? "", /连接断了/);
});

test("别处去掉了的：说明这一条不在了，重新读；放不下（409）、哪一项不对照服务端的说明", async () => {
  const store = useMemory.getState();
  const before = useChanges.getState().touched;
  const gone = await store.remove("别处去掉了的");
  assert.deepEqual([gone.message, gone.item === undefined && "gone" in gone && gone.gone], ["没有找到", true]);
  assert.ok(useChanges.getState().touched > before);
  reply = (response) => answer(response, 409, { status: 409, code: "conflict", detail: "永远带着的位置满了" });
  const full = await store.edit(items[0], { carry: "essential" });
  assert.deepEqual([full.message, "gone" in full && full.gone], ["永远带着的位置满了", false]);
  reply = (response) => answer(response, 400, { status: 400, code: "validation_failed", detail: "有一项不对", errors: [{ pointer: "#/text", detail: "最多 500 字" }] });
  const invalid = await store.edit(items[0], { text: "长" });
  assert.deepEqual(invalid.message !== undefined && invalid.problems, { "/text": "最多 500 字" });
});

test("自动记的开关：关了以后说明跟着变；没收到回答的看现在开没开着", async () => {
  const store = useMemory.getState();
  await store.load();
  await store.setAuto(false);
  assert.deepEqual([useMemory.getState().page?.auto.enabled, useMemory.getState().page?.auto.note, useMemory.getState().acting[autoKey]], [false, "关着", undefined]);
  reply = cut;
  assert.equal((await store.setAuto(true)).message, undefined);
  assert.equal(useMemory.getState().page?.auto.enabled, true);
});

test("看过了：攒着一起交，只记下还有几条没看过，画面上的不自己没了；没交上的过一会儿再交", async () => {
  const store = useMemory.getState();
  items.push(itemOf("早起", { is_new: true }));
  await store.load();
  store.saw("怕冷");
  store.saw("怕冷");
  store.saw("早起");
  await until("交了看过的", () => asked.length === 1);
  assert.equal(asked[0], 'POST /api/v1/memory/seen {"item_ids":["怕冷","早起"]}');
  await until("还有几条没看过", () => useMemory.getState().page?.recent.unseen === 0);
  assert.equal(useMemory.getState().page?.recent.items.length, 2);
});
