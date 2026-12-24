import assert from "node:assert/strict";
import type { ServerResponse } from "node:http";
import { after, beforeEach, test } from "node:test";

import type { Mail, MailEdit } from "@/api/generated/model";

import { openBrowser } from "../testing/browser.ts";
import { mailOf, recipientOf } from "../testing/mail.ts";
import { until } from "../testing/until.ts";

const browser = await openBrowser();
const { useSession } = await import("../auth/session.ts");
const { nextRead, useChanges } = await import("./changes.ts");
const { useMails } = await import("./mails.ts");
after(() => browser.close());

// 假服务端：一封邮件，照真的那样只换得到一次「正在发」；reply 不为空时由它回答（断线、出错），done 是真的去做
let mail: Mail;
let posted = 0; // 真的发出去了几封
let asked: string[] = [];
let overviews = 0;
let offline = false;
let reply: ((response: ServerResponse, done: () => void) => void) | null = null;
let pages: { waiting: Mail[]; expired: Mail[]; records: Mail[]; next_before: string | null }[] = [];
const answer = (response: ServerResponse, status: number, body: unknown) => void response.writeHead(status, { "Content-Type": status < 400 ? "application/json" : "application/problem+json" }).end(JSON.stringify(body));
const conflict = (response: ServerResponse, detail: string) => answer(response, 409, { status: 409, code: "conflict", title: "Conflict", detail });
const cutAfter = (response: ServerResponse, done: () => void) => (done(), void response.destroy()); // 做了，回答没到
const cutBefore = (response: ServerResponse) => void response.destroy(); // 没送到

const steps: Record<string, () => void> = {
  send: () => {
    if (mail.state === "waiting") posted++;
    mail = mailOf("m1", { ...mail, ...mailOf("m1", { state: "sent" }), version: mail.version, body: mail.body });
  },
  discard: () => (mail = mailOf("m1", { state: "discarded", version: mail.version })),
  retry: () => (mail = mailOf("m1", { state: "waiting", version: mail.version + 1 })),
};

// 假的钟：几秒的 setTimeout（隔一会儿看一次）由 pass 拨着走，请求自己的超时照常
const realSetTimeout = globalThis.setTimeout;
let waits: (() => void)[] = [];
globalThis.setTimeout = ((run: () => void, millis = 0, ...parameters: unknown[]) => {
  if (millis < 1000 || millis >= 30_000 || parameters.length) return realSetTimeout(run, millis, ...(parameters as []));
  waits.push(run);
  return undefined;
}) as unknown as typeof setTimeout;
const pass = async () => {
  await until("在等下一次看", () => waits.length > 0);
  waits.splice(0).forEach((run) => run());
};

beforeEach(() => {
  useSession.getState().signIn({ accessToken: "a", refreshToken: "r" });
  [mail, posted, asked, overviews, offline, reply, pages, waits] = [mailOf("m1"), 0, [], 0, false, null, [], []];
  useMails.setState({ known: {}, gone: {}, errors: {}, acting: {}, troubles: {}, drafts: {}, records: { waiting: null, expired: [], ids: [], nextBefore: null, loadingOlder: false, error: null } });
  useMails.getState().learn([mail], nextRead());
  browser.serve((request, body, response) => {
    if (offline) return void response.destroy();
    const url = request.url ?? "";
    if (url.startsWith("/api/v1/me")) return (overviews++, answer(response, 200, {}));
    if (request.method === "GET" && url === "/api/v1/mails/m1") return answer(response, 200, mail);
    if (request.method === "GET" && url.startsWith("/api/v1/mails")) return (asked.push(url), answer(response, 200, pages.shift()));
    asked.push(`${request.method} ${url.replace("/api/v1/mails/m1", "")} ${body}`);
    const given = body ? (JSON.parse(body) as MailEdit) : null;
    const name = url.split("/")[5];
    const done = () => {
      if (request.method === "PATCH" && given) mail = mailOf("m1", { version: given.version + 1, body: given.body ?? mail.body, subject: given.subject ?? mail.subject, written_label: "你改的，15:22" });
      else steps[name]();
    };
    if (reply) return reply(response, done);
    if (given && given.version !== mail.version) return conflict(response, "这一封在别处改过了：看过新的一版再点。没有发。");
    done();
    answer(response, 200, mail);
  });
});
const store = () => useMails.getState();
const now = () => store().known.m1?.mail;

test("点发送：做的时候不能再点，连点几下只请求一次，带着看着的那一版；做完开着的几处重新读", async () => {
  const before = useChanges.getState().touched;
  const first = store().send(mail);
  assert.equal(store().acting.m1, "send");
  assert.deepEqual([await store().send(mail), await store().discard("m1")], [false, false]);
  assert.equal(await first, true);
  assert.deepEqual([asked, posted, now()?.state, store().acting.m1], [['POST /send {"version":1}'], 1, "sent", undefined]);
  assert.ok(useChanges.getState().touched > before);
});

test("回答没到、其实发了：不再请求发送，自己看到发出去了", async () => {
  reply = cutAfter;
  assert.equal(await store().send(mail), true);
  assert.deepEqual([asked.length, posted, now()?.state, store().troubles.m1], [1, 1, "sent", undefined]);
});

test("断着网：一直写不知道、不能再点；连上以后看过两次都没动过，才说没送到、能再点", async () => {
  offline = true;
  const sending = store().send(mail);
  await until("写明不知道", () => store().troubles.m1?.kind === "unsure");
  for (let k = 0; k < 3; k++) await pass();
  await until("又在等", () => waits.length > 0);
  assert.deepEqual([store().acting.m1, store().troubles.m1], ["send", { kind: "unsure", step: "send" }]);
  offline = false;
  await pass(); // 看到一次还没动过：刚才那一下可能还在路上
  await until("又在等", () => waits.length > 0);
  assert.equal(store().acting.m1, "send");
  store().recheck("m1"); // 「现在就看看」：马上看，不用等
  assert.equal(await sending, false);
  assert.deepEqual([store().troubles.m1, store().acting.m1, posted, asked.length], [{ kind: "notDone", step: "send" }, undefined, 0, 0]);
  assert.equal(await store().send(mail), true);
  assert.deepEqual([posted, store().troubles.m1], [1, undefined]);
});

test("服务端里面出错了（500）：也可能已经发了，不当成没发，去看现在怎样", async () => {
  reply = (response, done) => (done(), answer(response, 500, { status: 500, code: "internal", title: "Internal Server Error", detail: "出错了" }));
  assert.equal(await store().send(mail), true);
  assert.deepEqual([now()?.state, store().troubles.m1, posted], ["sent", undefined, 1]);
});

test("看的时候正在发、网关说等太久（不是服务端的回答）：都不当成没发", async () => {
  reply = (response) => {
    mail = { ...mail, ...mailOf("m1", { state: "sending" }) };
    response.writeHead(504, { "Content-Type": "text/html" }).end("<html>gateway timeout</html>");
  };
  assert.equal(await store().send(mail), true);
  assert.deepEqual([now()?.state, now()?.can_send, store().troubles.m1], ["sending", false, undefined]);
});

test("别处改过了（409）：写服务端的说明，换成新的一版，没有发；到上限了也照它写", async () => {
  mail = mailOf("m1", { version: 2, body: "别处改的" });
  assert.equal(await store().send(mailOf("m1")), false);
  assert.deepEqual([store().troubles.m1, now()?.version, now()?.body, posted], [{ kind: "problem", message: "这一封在别处改过了：看过新的一版再点。没有发。" }, 2, "别处改的", 0]);
  reply = (response) => conflict(response, "今天已经发了 20 封，到上限了：明天再发。");
  await store().send(mail);
  assert.match(JSON.stringify(store().troubles.m1), /到上限了/);
  assert.equal(now()?.can_send, true);
});

test("不要了、再来一次、删：没收到回答的看现在怎样；删掉了的记着不在了", async () => {
  reply = cutAfter;
  assert.deepEqual([await store().discard("m1"), now()?.state], [true, "discarded"]);
  mail = mailOf("m1", { state: "failed" });
  store().learn([mail], nextRead());
  assert.deepEqual([await store().retry(mail), now()?.state, posted], [true, "waiting", 0]);
  browser.serve((request, _body, response) => {
    if (request.url?.startsWith("/api/v1/me")) return answer(response, 200, {});
    if (request.method === "DELETE") return void response.destroy();
    answer(response, 404, { status: 404, code: "not_found", title: "Not Found", detail: "没有找到" });
  });
  assert.deepEqual([await store().remove("m1"), now(), store().gone.m1], [true, undefined, true]);
});

test("只留最新的一版：作废的旧卡片、先发后到的都不盖掉；不再等着点时「等你处理」的数重新读", async () => {
  const settled = () => new Promise((resolve) => realSetTimeout(resolve, 30));
  await settled(); // 上一个测试里还没回来的
  const before = overviews;
  const early = nextRead();
  store().learn([mailOf("m1", { version: 3 })], nextRead());
  store().learn([mailOf("m1", { version: 1, state: "superseded" }), mailOf("m1", { version: 2 }), mailOf("m9", { state: "superseded" })], nextRead());
  store().learn([mailOf("m1", { version: 3, state: "expired" })], early);
  assert.deepEqual([now()?.version, now()?.state, store().known.m9], [3, "waiting", undefined]);
  await settled();
  assert.equal(overviews, before); // 还等着点：不用读
  store().learn([mailOf("m1", { version: 3, state: "sent" })], nextRead());
  await until("重新读了", () => overviews > before);
});

test("直接改字：存成新的一版就收起来；哪一项不对的写下来，字留着", async () => {
  store().startEdit(mail);
  store().touch("m1", { body: "改了" });
  store().touch("m1", { to: ["li"] });
  reply = (response) => answer(response, 400, { status: 400, code: "validation_failed", title: "Bad Request", detail: "内容不对", errors: [{ pointer: "#/to/0/address", detail: "要写完整的邮箱地址" }] });
  assert.equal(await store().save("m1"), false);
  assert.deepEqual([store().drafts.m1.problems, store().drafts.m1.touched], [{ "/to/0/address": "要写完整的邮箱地址" }, { body: "改了", to: ["li"] }]);
  reply = null;
  store().touch("m1", { to: ["wang@example.com"] });
  assert.equal(await store().save("m1"), true);
  assert.deepEqual([now()?.version, now()?.body, store().drafts.m1, posted], [2, "改了", undefined, 0]);
  assert.equal(asked.at(-1), 'PATCH  {"version":1,"body":"改了"}'); // 改回去了的不交
});

test("存的时候别处先改了：他写的留着，不盖掉别处的；看过以后照新的那一版接着存", async () => {
  store().startEdit(mail);
  store().touch("m1", { body: "我写的" });
  mail = mailOf("m1", { version: 2, body: "别处写的" });
  assert.equal(await store().save("m1"), false);
  assert.deepEqual([store().drafts.m1.touched, store().drafts.m1.base.version, now()?.body], [{ body: "我写的" }, 1, "别处写的"]);
  assert.deepEqual([await store().save("m1"), asked.length], [false, 1]); // 还没看过别处的：不交
  store().rebase("m1");
  assert.equal(await store().save("m1"), true);
  assert.deepEqual([mail.version, mail.body], [3, "我写的"]);
});

test("存的时候断了：其实存成了的收起来；没送到的字还在，能再存", async () => {
  store().startEdit(mail);
  store().touch("m1", { body: "我写的" });
  reply = cutAfter;
  assert.equal(await store().save("m1"), true);
  assert.deepEqual([now()?.version, store().drafts.m1], [2, undefined]);
  store().startEdit(now() as Mail);
  store().touch("m1", { body: "又写的" });
  reply = cutBefore;
  const saving = store().save("m1");
  await pass();
  assert.equal(await saving, false);
  assert.deepEqual([store().troubles.m1, store().drafts.m1.touched], [{ kind: "notDone", step: "edit" }, { body: "又写的" }]);
});

test("发送记录：往前翻的接上，重新读最新的一页时留着翻出来的；翻的时候又从头读过的不接", async () => {
  const sent = (id: string) => mailOf(id, { state: "sent", to: [recipientOf(`${id}@example.com`)] });
  pages = [
    { waiting: [mailOf("w")], expired: [mailOf("e", { state: "expired" })], records: [sent("c"), sent("b")], next_before: "b" },
    { waiting: [], expired: [], records: [sent("a")], next_before: null },
    { waiting: [], expired: [], records: [sent("d"), sent("c")], next_before: "c" },
  ];
  await store().open();
  assert.deepEqual([store().records.waiting, store().records.ids, store().records.nextBefore], [["w"], ["c", "b"], "b"]);
  assert.deepEqual([store().records.expired, store().known.e.mail.state], [["e"], "expired"]);
  await store().loadOlder();
  assert.deepEqual([asked.at(-1), store().records.ids, store().records.nextBefore], ["/api/v1/mails?before=b", ["c", "b", "a"], null]);
  await store().open();
  assert.deepEqual([store().records.ids, store().records.nextBefore], [["d", "c", "b", "a"], null]);
  offline = true;
  await store().open();
  assert.deepEqual([store().records.ids.length, !!store().records.error], [4, true]);
});
