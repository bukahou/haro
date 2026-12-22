import assert from "node:assert/strict";
import { after, beforeEach, test } from "node:test";

import { openBrowser } from "../testing/browser.ts";

const browser = await openBrowser();
const { useSession } = await import("../auth/session.ts");
const { apiRequest } = await import("./request.ts");
after(() => browser.close());

const saved = (accessToken: string, loginId: string) =>
  JSON.stringify({ state: { tokens: { accessToken, refreshToken: `refresh-of-${accessToken}` }, loginId }, version: 0 });

// 收到过的请求：路径和带的访问令牌
let received: string[] = [];

beforeEach(async () => {
  received = [];
  browser.visited.length = 0;
  browser.stored.set("haro-session", saved("mine-old", "my-login"));
  await useSession.persist.rehydrate();
  browser.serve((request, _body, response) => {
    received.push(`${request.url} ${request.headers.authorization ?? ""}`);
    response.setHeader("Content-Type", "application/json");
    if (request.url === "/api/v1/auth/refresh") {
      response.end(JSON.stringify({ access_token: "mine-new", refresh_token: "refresh-of-mine-new" }));
    } else if (request.headers.authorization === "Bearer mine-old") {
      response.writeHead(401).end("{}");
    } else {
      response.end(JSON.stringify({ ok: true }));
    }
  });
});

const say = () => apiRequest<{ ok: boolean }>({ url: "/say", method: "POST", data: { text: "记一笔 500" } });

test("访问令牌过期：换一对新的，重发一次", async () => {
  assert.deepEqual(await say(), { ok: true });
  assert.deepEqual(received, ["/say Bearer mine-old", "/api/v1/auth/refresh ", "/say Bearer mine-new"]);
  assert.deepEqual(browser.visited, []);
});

test("别的标签页刚换过令牌（同一次登录）：直接用新的，不再换", async () => {
  browser.stored.set("haro-session", saved("mine-new", "my-login"));
  assert.deepEqual(await say(), { ok: true });
  assert.deepEqual(received, ["/say Bearer mine-old", "/say Bearer mine-new"]);
  assert.deepEqual(browser.visited, []);
});

test("别的标签页换了一个账号登录：这句不进后一个人的账号，整页重来；晚到的 storage 事件不用再来一次", async () => {
  browser.stored.set("haro-session", saved("theirs", "their-login"));
  await assert.rejects(say());
  assert.deepEqual(received, ["/say Bearer mine-old"]);
  assert.deepEqual(browser.visited, ["/"]);
  browser.storageChanged("haro-session");
  await new Promise((resolve) => setTimeout(resolve, 10));
  assert.deepEqual(browser.visited, ["/"]);
  assert.equal(useSession.getState().tokens?.accessToken, "theirs");
});

test("别的标签页登出了：回登录页，不拿旧的刷新令牌去换", async () => {
  browser.stored.set("haro-session", JSON.stringify({ state: { tokens: null, loginId: null }, version: 0 }));
  await assert.rejects(say());
  assert.deepEqual(received, ["/say Bearer mine-old"]);
  assert.deepEqual(browser.visited, ["/login"]);
});

test("storage 事件：同一次登录换了令牌不动，换了一次登录整页重来", async () => {
  browser.stored.set("haro-session", saved("mine-new", "my-login"));
  browser.storageChanged("haro-session");
  await new Promise((resolve) => setTimeout(resolve, 10));
  assert.deepEqual(browser.visited, []);
  assert.equal(useSession.getState().tokens?.accessToken, "mine-new");
  browser.stored.set("haro-session", saved("theirs", "their-login"));
  browser.storageChanged("haro-session");
  await new Promise((resolve) => setTimeout(resolve, 10));
  assert.deepEqual(browser.visited, ["/"]);
});
