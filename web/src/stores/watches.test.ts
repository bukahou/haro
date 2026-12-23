import assert from "node:assert/strict";
import type { ServerResponse } from "node:http";
import { after, beforeEach, mock, test } from "node:test";

import type { Watch, WatchCheck } from "@/api/generated/model";

import { openBrowser } from "../testing/browser.ts";
import { until } from "../testing/until.ts";

const browser = await openBrowser();
const { useSession } = await import("../auth/session.ts");
const { joinedChecks, openForm, useWatches } = await import("./watches.ts");
const { useOverlay } = await import("../components/overlay.tsx");
const { emptyWatch, watchInputOf } = await import("../components/watches/draft.ts");
after(() => browser.close());

const options = { kinds: [], every: [], default_every_hours: 24, days: [], default_days: 30 };
const watchOf = (id: number, more: Partial<Watch> = {}) => ({ watch_id: id, kind: "page", what: `第 ${id} 件`, value: "100円", can_pause: true, can_resume: false, updated_at: "2026-12-24T00:00:00Z", ...more }) as Watch;
const draft = { ...emptyWatch("page", "2026-12-24", "2027-01-23"), what: "耳机", url: "https://a.example.com/" };
const input = watchInputOf(draft, undefined);

// 假服务端：有哪几件；create 是收到「盯一件」时怎么办
let watches: Watch[] = [];
let create: (response: ServerResponse) => void = () => undefined;
let asked: string[] = [];
const answer = (response: ServerResponse, status: number, body: unknown) => void response.writeHead(status, { "Content-Type": status < 400 ? "application/json" : "application/problem+json" }).end(JSON.stringify(body));
beforeEach(() => {
  useSession.getState().signIn({ accessToken: "a", refreshToken: "r" });
  useWatches.setState({ order: null, known: {}, missing: {}, attempts: {}, made: null, checks: {}, checkErrors: {} });
  useOverlay.setState({ toast: null });
  [watches, asked] = [[watchOf(1)], []];
  create = (response) => {
    watches = [watchOf(2, { what: "耳机" }), ...watches];
    answer(response, 201, watches[0]);
  };
  browser.serve((request, body, response) => {
    asked.push(`${request.method} ${request.url} ${body}`);
    if (request.url === "/api/v1/watches") return request.method === "POST" ? create(response) : answer(response, 200, { watches, options });
    const found = watches.find((watch) => request.url === `/api/v1/watches/${watch.watch_id}`);
    if (!found) return answer(response, 404, { code: "not_found", title: "Not Found", detail: "找不到这项内容。", status: 404 });
    if (request.method === "PATCH") Object.assign(found, JSON.parse(body), { updated_at: "2026-12-24T01:00:00Z" });
    answer(response, 200, found);
  });
});
const state = () => useWatches.getState();
const toast = () => useOverlay.getState().toast?.text ?? null;

test("盯上了：表单开着的给他看一眼现在的值；人在别的页的说一声；清单里多了一件", async () => {
  await state().load();
  const close = openForm("new");
  await state().create(draft, input);
  assert.deepEqual([state().made?.watch_id, state().attempts.new, toast()], [2, undefined, null]);
  await until("清单重新读", () => state().order?.join() === "2,1");
  close();
  assert.equal(state().made, null); // 离开那一页：下次打开是空的表单
  await state().create(draft, input);
  assert.deepEqual([state().made, toast()], [null, "盯上了「耳机」，在「我的 → 盯着的」里看"]);
});

test("盯不了：什么都没建，标出是哪一项，填的东西还在；人在别的页的也说一声", async () => {
  await state().load();
  create = (response) => answer(response, 400, { code: "validation_failed", title: "Bad Request", detail: "请求的内容不对", status: 400, errors: [{ pointer: "#/page/url", detail: "网站不让我看" }] });
  await state().create(draft, input);
  const attempt = state().attempts.new;
  assert.deepEqual([attempt.waiting, attempt.draft, attempt.problems], [false, draft, { "/page/url": "网站不让我看" }]);
  assert.match(toast() ?? "", /没盯成「耳机」/);
  state().forget("new");
  assert.equal(state().attempts.new, undefined);
});

test("等的时候点取消：请求断开，查了没有做成，回到填好的表单；其实已经做成了的照做成了算", async () => {
  await state().load();
  let dropped = false;
  create = (response) => void response.on("close", () => (dropped = true));
  const close = openForm("new");
  const cancelled = async () => {
    const done = state().create(draft, input);
    await until("服务端收到了", () => asked.some((line) => line.startsWith("POST")));
    assert.equal(state().attempts.new.waiting, true);
    void state().create(draft, input); // 连点两下
    state().cancel("new");
    assert.equal(state().attempts.new.settling, "cancelled");
    state().forget("new"); // 还在等的不会就这么忘掉
    await done;
  };
  await cancelled();
  await until("请求断开了", () => dropped);
  assert.deepEqual([state().attempts.new.waiting, state().attempts.new.message, toast(), asked.filter((line) => line.startsWith("POST")).length], [false, null, "取消了，没有盯", 1]);
  asked = [];
  create = () => void (watches = [watchOf(3, { what: "耳机" }), ...watches]); // 刚好做成了，回答没到
  await cancelled();
  assert.deepEqual([state().made?.watch_id, state().attempts.new], [3, undefined]);
  close();
});

test("连接断了：隔几秒再问做成了没有，网络回来就知道；一直不回来的照实说不知道", async () => {
  mock.timers.enable({ apis: ["setTimeout"] });
  try {
    for (const [failures, message] of [[1, "连接断了，没有成。再点一次。"], [9, "连接断了，不知道成了没有。连上以后先回清单看一眼，没有再点。"]] as const) {
      let left = -1; // 交上去以后，清单还有几次问不到
      browser.serve((request, _body, response) => {
        if (request.method === "POST") left = failures;
        const lost = request.method === "POST" || (request.url === "/api/v1/watches" && left-- > 0);
        return lost ? void response.destroy() : answer(response, 200, { watches, options });
      });
      const done = state().create(draft, input);
      let finished = false;
      void done.then(() => (finished = true));
      for (let i = 0; i < 400 && !finished; i++) {
        await new Promise((resolve) => setImmediate(resolve));
        if (i % 20 === 19) mock.timers.tick(3000);
      }
      assert.ok(finished, "一直没等到结果");
      assert.equal(state().attempts.new.message, message);
      state().forget("new");
    }
  } finally {
    mock.timers.reset();
  }
});

test("停下、重开：回来的是现在的样子；在别处删了的说得出不在了", async () => {
  await state().load();
  assert.equal(await state().setPaused(1, true), null);
  assert.ok(asked.includes('PATCH /api/v1/watches/1 {"paused":true}'));
  assert.equal(await state().letGo(1), null); // 到期了的不盯了
  assert.ok(asked.includes('PATCH /api/v1/watches/1 {"let_go":true}'));
  watches = [];
  assert.equal(await state().setPaused(1, false), "找不到这项内容。");
  assert.deepEqual([state().known[1], state().missing[1].gone], [undefined, true]);
});

test("看过的：重新读到的一页接上往前翻出来的；中间隔着没读到的只留这一页", () => {
  const check = (id: number) => ({ check_id: id }) as WatchCheck;
  const ids = (list: { checks: WatchCheck[]; nextBefore: number | null }) => [list.checks.map((one) => one.check_id).join(), list.nextBefore];
  const held = { checks: [5, 4, 3, 2].map(check), nextBefore: 2 };
  assert.deepEqual(ids(joinedChecks(held, { checks: [6, 5].map(check), next_before: 5 })), ["6,5,4,3,2", 2]);
  assert.deepEqual(ids(joinedChecks(held, { checks: [9, 8].map(check), next_before: 8 })), ["9,8", 8]);
  assert.deepEqual(ids(joinedChecks(held, { checks: [6, 5].map(check), next_before: null })), ["6,5", null]); // 换了盯什么，以前的没有了
  assert.deepEqual(ids(joinedChecks(undefined, { checks: [], next_before: null })), ["", null]);
});
