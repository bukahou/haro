import assert from "node:assert/strict";
import { after, test } from "node:test";

import { openBrowser } from "../testing/browser.ts";

const browser = await openBrowser();
const { default: axios } = await import("axios");
axios.defaults.adapter = "fetch"; // Node 里平常的那种收不了文件（responseType: "blob"）
const { useSession } = await import("../auth/session.ts");
const { fetchExpenseTable } = await import("./expenseExport.ts");
const { problemMessage } = await import("./problem.ts");
const { getFile } = await import("./generated/conversations/conversations.ts");
after(() => browser.close());

test("账目表格：带着登录去取，按月、全部；文件名照响应头里的", async () => {
  useSession.getState().signIn({ accessToken: "a", refreshToken: "r" });
  const asked: (string | undefined)[] = [];
  browser.serve((request, _body, response) => {
    asked.push(request.url, request.headers.authorization);
    response.writeHead(200, { "Content-Type": "text/csv", "Content-Disposition": 'attachment; filename="expenses-2026-12.csv"' }).end("\ufeff日期\r\n");
  });
  const table = await fetchExpenseTable("2026-12");
  assert.deepEqual([table.name, new Uint8Array(await table.content.arrayBuffer()).length], ["expenses-2026-12.csv", 11]); // 开头的标记也在
  await fetchExpenseTable();
  assert.deepEqual(asked, ["/api/v1/expenses/export?month=2026-12", "Bearer a", "/api/v1/expenses/export", "Bearer a"]);
});

test("没下载成：写服务端说的原因；收到的不是表格（网关的页面）不当成表格；没读懂的、断了的也有话说", async () => {
  const why = async (answer: Parameters<typeof browser.serve>[0]) => {
    browser.serve(answer);
    return fetchExpenseTable().then(
      () => "存了",
      (failure: unknown) => problemMessage(failure),
    );
  };
  assert.equal(await why((_request, _body, response) => void response.writeHead(503, { "Content-Type": "application/problem+json" }).end(JSON.stringify({ code: "feature_unavailable", title: "x", status: 503, detail: "记账现在用不了" }))), "记账现在用不了");
  assert.match(await why((_request, _body, response) => void response.writeHead(200, { "Content-Type": "text/html" }).end("<html>请登录</html>")), /收到的不是表格/);
  assert.equal(await why((_request, _body, response) => void response.destroy()), "连接断了，没收到回答");
  assert.match(await why((_request, _body, response) => void response.writeHead(502, { "Content-Type": "application/json" }).end("半截{")), /502/);
});

test("取回文件：没有了的认得出来（说明也是当文件收下来的）", async () => {
  browser.serve((_request, _body, response) => void response.writeHead(404, { "Content-Type": "application/problem+json" }).end(JSON.stringify({ code: "not_found", title: "x", status: 404, detail: "没有这一项" })));
  await assert.rejects(getFile("f1"), (failure) => problemMessage(failure) === "没有这一项");
});
