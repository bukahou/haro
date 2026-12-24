import assert from "node:assert/strict";
import { after, beforeEach, test } from "node:test";

import type { AccountClosing } from "../api/generated/model";
import { openBrowser } from "../testing/browser.ts";

const browser = await openBrowser();
const { useSession } = await import("../auth/session.ts");
const { useClosed } = await import("./closing.ts");
const { getOverview, getAccountClosing } = await import("../api/generated/me/me.ts");
const { sendMessageStream } = await import("../api/stream.ts");
const { problemMessage } = await import("../api/problem.ts");
after(() => browser.close());

const closingPage: AccountClosing = { state: "closing", title: "正在注销，1月23日彻底删除", sections: [], problems: ["谷歌邮箱：会接着试"], can_close: false, blocked_note: null, confirm_name: null, can_undo: true, due_at: "2027-01-23T00:00:00Z" };
const problem = (code: string, detail: string, status: number) => ({ type: "about:blank", title: "x", code, detail, status });

let received: string[];

beforeEach(() => {
  received = [];
  browser.visited.length = 0;
  useClosed.setState({ closed: null });
  useSession.getState().signIn({ accessToken: "a", refreshToken: "r" });
});

function serve(answers: Record<string, [number, unknown]>) {
  browser.serve((request, body, response) => {
    received.push(`${request.method} ${request.url} ${body}`.trim());
    const [status, answer] = answers[`${request.method} ${request.url?.split("?")[0]}`] ?? [404, problem("not_found", "没有", 404)];
    response.writeHead(status, { "Content-Type": status < 400 ? "application/json" : "application/problem+json" }).end(JSON.stringify(answer));
  });
}

test("注销：交上去的是输的名字；服务端最后那次的回答留着看，登录清掉，写明是注销了的", async () => {
  serve({ "POST /api/v1/me/closing": [200, closingPage] });
  await useClosed.getState().close("妈妈");
  assert.deepEqual(received, ['POST /api/v1/me/closing {"display_name":"妈妈"}']);
  assert.deepEqual([useClosed.getState().closed, useSession.getState().tokens, useSession.getState().ended], [closingPage, null, "closed"]);
  assert.deepEqual(browser.visited, []); // 去哪由外壳定：还要看完那几句
  useSession.getState().signIn({ accessToken: "b", refreshToken: "r" });
  assert.equal(useSession.getState().ended, null);
});

test("没注销成（名字不对、管理员）：登录还在，什么都没清", async () => {
  serve({ "POST /api/v1/me/closing": [409, problem("conflict", "管理员的账号不能注销", 409)] });
  await assert.rejects(useClosed.getState().close("主人"), (failure) => problemMessage(failure) === "管理员的账号不能注销");
  assert.deepEqual([useClosed.getState().closed, useSession.getState().tokens?.accessToken], [null, "a"]);
});

test("正在注销的登录回来：别的接口都是 403 account_closing —— 去注销那一页，⛔ 不刷新令牌、不退出；说话的那个接口也一样", async () => {
  const closing: [number, unknown] = [403, problem("account_closing", "账号正在注销。", 403)];
  serve({ "GET /api/v1/me/overview": closing, "POST /api/v1/conversations/voice/messages": closing, "GET /api/v1/me/closing": [200, closingPage] });
  await assert.rejects(getOverview());
  assert.deepEqual(browser.visited, ["/closing"]);
  await assert.rejects(sendMessageStream("voice", { text: "你好" }, () => undefined));
  assert.deepEqual(browser.visited, ["/closing", "/closing"]);
  assert.equal((await getAccountClosing()).title, closingPage.title);
  assert.ok(!received.some((line) => line.includes("/auth/refresh")));
  assert.equal(useSession.getState().tokens?.accessToken, "a");
  window.location.pathname = "/closing"; // 已经在那一页了：不再整页重来
  await assert.rejects(getOverview());
  assert.equal(browser.visited.length, 2);
  window.location.pathname = "/";
});

test("别的 403（不是管理员）不动；在别处注销了的：令牌、刷新都不认，退出登录并写明登录失效了", async () => {
  serve({ "GET /api/v1/me/overview": [403, problem("forbidden", "只有管理员", 403)] });
  await assert.rejects(getOverview());
  assert.deepEqual([browser.visited, useSession.getState().tokens?.accessToken], [[], "a"]);
  serve({ "GET /api/v1/me/overview": [401, problem("invalid_token", "登录已失效", 401)], "POST /api/v1/auth/refresh": [401, problem("invalid_token", "登录已失效", 401)] });
  await assert.rejects(getOverview());
  assert.deepEqual([useSession.getState().tokens, useSession.getState().ended], [null, "expired"]);
});
