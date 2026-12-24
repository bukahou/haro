import assert from "node:assert/strict";
import type { IncomingMessage, ServerResponse } from "node:http";
import { after, beforeEach, test } from "node:test";

import { openBrowser } from "../testing/browser.ts";

const browser = await openBrowser();
const { useSession } = await import("../auth/session.ts");
const { ExportDownload, DownloadBroken } = await import("./exportDownload.ts");
const { problemMessage } = await import("./problem.ts");
after(() => browser.close());

const whole = Buffer.from(Array.from({ length: 300_000 }, (_, index) => index % 251));

// 记着写了什么的假的存处
function sinkInMemory() {
  const calls: string[] = [];
  let kept = Buffer.alloc(0);
  return {
    kind: "disk" as const,
    calls,
    saved: () => kept,
    write: async (chunk: Uint8Array) => void (kept = Buffer.concat([kept, chunk])),
    restart: async () => {
      calls.push("restart");
      kept = Buffer.alloc(0);
    },
    finish: async () => void calls.push("finish"),
    discard: async () => {
      calls.push("discard");
      kept = Buffer.alloc(0);
    },
  };
}

let asked: { range?: string; ifRange?: string; authorization?: string }[] = [];
type Answer = (request: IncomingMessage, response: ServerResponse) => void;
let answers: Answer[] = [];

const problem = (response: ServerResponse, status: number, code: string, detail: string) =>
  void response.writeHead(status, { "Content-Type": "application/problem+json" }).end(JSON.stringify({ type: "about:blank", code, title: "x", status, detail }));
// 照要的从哪里起给；upTo 给到哪里就断
const give = ({ version = '"v1"', upTo = whole.length, content = whole }: { version?: string; upTo?: number; content?: Buffer } = {}): Answer => (request, response) => {
  const from = request.headers["if-range"] === version ? Number(/bytes=(\d+)-/.exec(request.headers.range ?? "")?.[1] ?? 0) : 0;
  response.writeHead(from ? 206 : 200, { "Content-Type": "application/zip", ETag: version, "Content-Length": content.length - from, ...(from && { "Content-Range": `bytes ${from}-${content.length - 1}/${content.length}` }) });
  response.write(content.subarray(from, Math.max(from, upTo)), () => (upTo < content.length ? setTimeout(() => response.destroy(), 20) : response.end()));
};

beforeEach(() => {
  asked = [];
  browser.visited.length = 0;
  useSession.getState().signIn({ accessToken: "a", refreshToken: "r" });
  browser.serve((request, _body, response) => {
    if (request.url === "/api/v1/auth/refresh") return void response.writeHead(200, { "Content-Type": "application/json" }).end(JSON.stringify({ access_token: "a2", refresh_token: "r2" }));
    asked.push({ range: request.headers.range, ifRange: request.headers["if-range"] as string | undefined, authorization: request.headers.authorization });
    (answers.length > 1 ? answers.shift()! : answers[0])(request, response);
  });
});

const quick = [1, 1, 1];
const outcome = (work: Promise<void>) => work.then(() => "下完了", (failure: unknown) => (failure instanceof DownloadBroken ? "断了" : problemMessage(failure)));

test("一口气下完：带着登录，收到多少写多少，最后才存成", async () => {
  answers = [give()];
  const sink = sinkInMemory();
  const seen: number[] = [];
  assert.equal(await outcome(new ExportDownload(sink, whole.length, ({ received }) => seen.push(received), quick).run(new AbortController().signal)), "下完了");
  assert.ok(sink.saved().equals(whole));
  assert.deepEqual([sink.calls, asked], [["finish"], [{ range: undefined, ifRange: undefined, authorization: "Bearer a" }]]);
  assert.equal(seen.at(-1), whole.length);
});

test("断在半路：从断的地方接着下，存的一个字节不差；令牌中途过期就换一张", async () => {
  answers = [give({ upTo: 90_000 }), give({ upTo: 200_000 }), (_request, response) => problem(response, 401, "token_expired", "x"), give()];
  const sink = sinkInMemory();
  const waiting: boolean[] = [];
  assert.equal(await outcome(new ExportDownload(sink, whole.length, (progress) => waiting.push(progress.waiting), quick).run(new AbortController().signal)), "下完了");
  assert.ok(sink.saved().equals(whole));
  assert.deepEqual(sink.calls, ["finish"]);
  assert.deepEqual([asked[1].range, asked[1].ifRange, asked[3].authorization, asked.length], [`bytes=${90_000}-`, '"v1"', "Bearer a2", 4]);
  assert.ok(waiting.includes(true));
});

test("中间的代理没写多大、给到一半就好好地结束：没到服务端说的大小，也接着下", async () => {
  answers = [(_request, response) => void response.writeHead(200, { "Content-Type": "application/zip", ETag: '"v1"' }).end(whole.subarray(0, 90_000)), give()];
  const sink = sinkInMemory();
  assert.equal(await outcome(new ExportDownload(sink, whole.length, () => undefined, quick).run(new AbortController().signal)), "下完了");
  assert.ok(sink.saved().equals(whole));
  assert.equal(asked[1].range, `bytes=${90_000}-`);
});

test("断了以后服务端换了一份：前面存的不算，从头来，不拼成一份坏的", async () => {
  const another = Buffer.from(whole).reverse();
  answers = [give({ upTo: 90_000 }), give({ version: '"v2"', content: another })];
  const sink = sinkInMemory();
  assert.equal(await outcome(new ExportDownload(sink, whole.length, () => undefined, quick).run(new AbortController().signal)), "下完了");
  assert.ok(sink.saved().equals(another));
  assert.deepEqual(sink.calls, ["restart", "finish"]);
});

test("一直接不上：说断了，存了的还在；再点一次接着下", async () => {
  answers = [give({ upTo: 90_000 }), (_request, response) => void response.destroy()];
  const sink = sinkInMemory();
  const download = new ExportDownload(sink, whole.length, () => undefined, quick);
  assert.equal(await outcome(download.run(new AbortController().signal)), "断了");
  assert.deepEqual([sink.saved().length, sink.calls], [90_000, []]);
  answers = [give()];
  assert.equal(await outcome(download.run(new AbortController().signal)), "下完了");
  assert.ok(sink.saved().equals(whole));
});

test("没下成的照服务端说的写，不存：没有了、网关的页面、说是 200 却不是压缩包；半份丢掉", async () => {
  for (const [answer, said] of [
    [(_request: IncomingMessage, response: ServerResponse) => problem(response, 404, "not_found", "找不到这项内容。"), "找不到这项内容。"],
    [(_request: IncomingMessage, response: ServerResponse) => void response.writeHead(200, { "Content-Type": "text/html" }).end("<html>请登录</html>"), "收到的不是压缩包"],
    [(_request: IncomingMessage, response: ServerResponse) => void response.writeHead(403, { "Content-Type": "text/html" }).end("<html>"), "Forbidden"],
  ] as const) {
    answers = [answer];
    const sink = sinkInMemory();
    assert.ok((await outcome(new ExportDownload(sink, 10, () => undefined, quick).run(new AbortController().signal))).startsWith(said), said);
    assert.deepEqual([sink.calls, sink.saved().length], [["discard"], 0]);
  }
  answers = [give({ upTo: 90_000 }), (_request, response) => problem(response, 404, "not_found", "找不到这项内容。")]; // 下到一半满了期限
  const sink = sinkInMemory();
  assert.equal(await outcome(new ExportDownload(sink, whole.length, () => undefined, quick).run(new AbortController().signal)), "找不到这项内容。");
  assert.deepEqual(sink.calls, ["discard"]);
});

test("不下了：马上停，不留半份；正在注销的去注销那一页", async () => {
  answers = [(request, response) => void give({ upTo: 90_000 })(request, response)];
  const sink = sinkInMemory();
  const stop = new AbortController();
  const running = outcome(new ExportDownload(sink, whole.length, ({ received }) => received > 0 && stop.abort(), [10_000]).run(stop.signal));
  assert.notEqual(await running, "下完了");
  assert.deepEqual(sink.calls, ["discard"]);

  answers = [(_request, response) => problem(response, 403, "account_closing", "账号正在注销。")];
  await outcome(new ExportDownload(sinkInMemory(), 10, () => undefined, quick).run(new AbortController().signal));
  assert.deepEqual(browser.visited, ["/closing"]);
  assert.ok(useSession.getState().tokens); // 登录还在：要靠它撤销
});
