import assert from "node:assert/strict";
import type { ServerResponse } from "node:http";
import { after, beforeEach, test } from "node:test";

import type { FixedCost } from "@/api/generated/model";

import { openBrowser } from "../testing/browser.ts";
import { until } from "../testing/until.ts";

const browser = await openBrowser();
const { useSession } = await import("../auth/session.ts");
const { askKey, useFixedCosts } = await import("./fixedCosts.ts");
const { useChanges } = await import("./changes.ts");
after(() => browser.close());

const ask = (due_on: string) => ({ due_on, label: `${due_on} 这次多少？` });
const costOf = (id: string, more: Partial<FixedCost> = {}) => ({ fixed_cost_id: id, name: id, next: "2026-12-27", next_amount: null, asking: [], updated_at: "2026-12-24T00:00:00Z", ...more }) as unknown as FixedCost;

// 假服务端：有哪几条；reply 不为空时由它回答（出错、断线）
let costs: FixedCost[] = [];
let hints: string[] = [];
let asked: string[] = [];
let reply: ((response: ServerResponse, done: () => void) => void) | null = null;
const answer = (response: ServerResponse, status: number, body: unknown) => void response.writeHead(status, { "Content-Type": status < 400 ? "application/json" : "application/problem+json" }).end(JSON.stringify(body));
beforeEach(() => {
  useSession.getState().signIn({ accessToken: "a", refreshToken: "r" });
  useFixedCosts.setState({ list: null, order: [], listError: null, known: {}, missing: {}, acting: {} });
  [costs, hints, asked, reply] = [[costOf("rent"), costOf("power", { asking: [ask("2026-12-25"), ask("2026-11-25")] })], ["h1"], [], null];
  browser.serve((request, body, response) => {
    const url = request.url ?? "";
    if (request.method !== "GET") asked.push(`${request.method} ${url} ${body}`);
    if (url === "/api/v1/fixed-costs" && request.method === "GET") return answer(response, 200, { fixed_costs: costs, hints: hints.map((hint_id) => ({ hint_id })), repeats: [], monthly_note: "一个月大约 80000 日元" });
    const id = url.split("/")[4];
    const found = costs.find((one) => one.fixed_cost_id === id);
    const act = () => {
      if (url.endsWith("/accept") || url.endsWith("/dismiss")) hints = [];
      if (url.endsWith("/accept") || (url === "/api/v1/fixed-costs" && request.method === "POST")) costs = [...costs, costOf("new", { name: "网费" })];
      if (url.endsWith("/record") && found) found.asking = found.asking.filter((one) => one.due_on !== (JSON.parse(body) as { due_on: string }).due_on);
      if (request.method === "PATCH" && found) Object.assign(found, JSON.parse(body), { updated_at: "2026-12-24T01:00:00Z" });
      if (request.method === "DELETE") costs = costs.filter((one) => one !== found);
      return url.endsWith("/accept") || url === "/api/v1/fixed-costs" ? costs.at(-1) : found;
    };
    if (request.method === "GET") return found ? answer(response, 200, found) : answer(response, 404, { code: "not_found", title: "Not Found", detail: "找不到这项内容。", status: 404 });
    if (reply) return reply(response, act);
    const body_ = act();
    if (request.method === "DELETE" || url.endsWith("/dismiss")) return void response.writeHead(204).end();
    answer(response, 200, body_);
  });
});
const state = () => useFixedCosts.getState();
const touched = () => useChanges.getState().touched;

test("答一次：带着是哪一次；答完手上的那一条跟着变，别的几页重新读", async () => {
  await state().load();
  const before = touched();
  const outcome = await state().answer("power", "2026-11-25", { amount: { amount: "7000", currency: "JPY" } });
  assert.deepEqual(asked, ['POST /api/v1/fixed-costs/power/record {"amount":{"amount":"7000","currency":"JPY"},"due_on":"2026-11-25"}']);
  assert.deepEqual(outcome.fixedCost?.asking.map((one) => one.due_on), ["2026-12-25"]);
  assert.deepEqual(state().known.power.fixedCost.asking.map((one) => one.due_on), ["2026-12-25"]);
  assert.ok(touched() > before && !state().acting[askKey("power", "2026-11-25")]);
});

test("别处已经答过了：说服务端写的原因，几处重新读", async () => {
  await state().load();
  const before = touched();
  reply = (response) => answer(response, 409, { code: "conflict", title: "Conflict", detail: "这一次已经答过了，或者没有这一次", status: 409 });
  const refused = await state().answer("power", "2026-12-25", { skip: true });
  assert.deepEqual([refused.message, refused.message !== undefined && refused.moved], ["这一次已经答过了，或者没有这一次", true]);
  assert.ok(touched() > before);
});

test("没收到回答的先查一查：做成了的照做成了算，没做成的说连接断了", async () => {
  await state().load();
  const cut = (done: boolean) => (reply = (response, act) => void (done && act(), response.destroy()));
  cut(true);
  assert.equal((await state().answer("power", "2026-12-25", { skip: true })).message, undefined);
  assert.equal((await state().change("rent", { paused: true })).message, undefined);
  assert.equal((await state().create({ name: "网费", rrule: "FREQ=MONTHLY", start: "2026-12-27" })).fixedCost?.fixed_cost_id, "new");
  assert.equal((await state().answerHint("h1", true)).message, undefined);
  cut(false);
  for (const outcome of [await state().answer("power", "2026-11-25", { skip: true }), await state().change("rent", { name: "x" })]) assert.equal(outcome.message, "连接断了，没收到回答");
});

test("规律：答了清单里就没有了；哪一项不对的指得出来；在别处删掉的说不在了", async () => {
  await state().load();
  assert.equal((await state().answerHint("h1", false)).fixedCost, null);
  await state().load();
  assert.deepEqual(state().list?.hints, []);
  reply = (response) => answer(response, 400, { code: "invalid_request", title: "Bad Request", detail: "名字要写", status: 400, errors: [{ pointer: "#/name", detail: "要写" }] });
  const refused = await state().change("rent", { name: "" });
  assert.deepEqual([refused.message, refused.message !== undefined && refused.problems, refused.message !== undefined && refused.moved], ["名字要写", { "/name": "要写" }, false]);
  reply = null;
  costs = costs.slice(1);
  await state().read("rent");
  assert.ok(state().missing.rent.gone && !state().known.rent);
});

test("连点两下只交一次；先发的清单后到时不盖掉后发的", async () => {
  await state().load();
  await Promise.all([state().answer("power", "2026-12-25", { skip: true }), state().answer("power", "2026-12-25", { skip: true })]);
  assert.equal(asked.length, 1);
  await state().remove("rent");
  await until("清单里没有了", () => state().order.join() === "power" && !state().known.rent);
});
