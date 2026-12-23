import assert from "node:assert/strict";
import type { IncomingMessage, ServerResponse } from "node:http";
import { after, beforeEach, test } from "node:test";

import type { ClientConfig, Turn } from "@/api/generated/model";

import { openBrowser } from "../testing/browser.ts";

const browser = await openBrowser();
const { useSession } = await import("../auth/session.ts");
const { useClientConfig } = await import("./clientConfig.ts");
const { useChat } = await import("./chat.ts");
const { newConversationTray, usePictures } = await import("./pictures.ts");
after(() => browser.close());

const image = (name: string, bytes = 10) => new File([new Uint8Array(bytes)], name, { type: "image/png" });
const json = (response: ServerResponse, body: unknown, status = 200) => void response.writeHead(status, { "Content-Type": "application/json" }).end(JSON.stringify(body));
const problem = (response: ServerResponse, status: number, code: string, detail: string, errors?: object[]) => json(response, { code, title: "x", status, detail, errors }, status);

let conversationId = "";
let bodies: Record<string, unknown>[] = []; // 说的几句
let stored = [] as Turn[];
let uploads = 0;
let types: (string | undefined)[] = [];
let onUpload: (response: ServerResponse, request: IncomingMessage) => void;
let onMessage: (response: ServerResponse) => void;

const store = (body: Record<string, unknown>) => stored.push({ seq: stored.length + 1, at: null, said: body.text as string, attachments: (body.attachments as string[]) ?? [], reply: [{ type: "text", text: "看到了" }] });
const answer = (response: ServerResponse) => {
  store(bodies.at(-1) as Record<string, unknown>);
  response.writeHead(200, { "Content-Type": "text/event-stream" });
  response.end(`data: {"type":"started","turn_id":"t1"}\n\ndata: {"type":"done","status":"completed"}\n\n`);
};
const accept = (response: ServerResponse) => json(response, { attachment_id: `a${++uploads}`, width: 1, height: 1 }, 201);

beforeEach(() => {
  conversationId = crypto.randomUUID();
  [bodies, stored, uploads, types, onUpload, onMessage] = [[], [], 0, [], accept, answer];
  usePictures.setState({ known: {}, trays: {} });
  useClientConfig.setState({ config: { limits: { message_max_attachments: 3, attachment_max_bytes: 100 } } as ClientConfig });
  useSession.getState().signIn({ accessToken: "a", refreshToken: "r" });
  browser.serve((request, body, response) => {
    if (request.method !== "POST" && !request.url?.includes("/turns")) return json(response, []);
    if (request.method !== "POST") return json(response, { turns: stored, answering: false, next_before: null, next_after: null });
    if (request.url?.endsWith("/attachments")) {
      types.push(request.headers["content-type"]);
      return onUpload(response, request);
    }
    if (request.url?.endsWith("/conversations")) return json(response, { conversation_id: conversationId }, 201);
    bodies.push(JSON.parse(body));
    onMessage(response);
  });
});

const pictures = () => usePictures.getState();
const tray = (name = conversationId) => (pictures().trays[name] ?? []).map((key) => pictures().known[key]);
const until = async (done: () => boolean) => {
  for (let i = 0; !done(); i++) {
    assert.ok(i < 200, "等太久了");
    await new Promise((resolve) => setTimeout(resolve, 5));
  }
};
const thread = () => useChat.getState().threads[conversationId];

test("选了就开始传，一次传一张；放不下的、太大的不加，说得出是哪一种", async () => {
  let together = 0;
  let most = 0;
  onUpload = (response) => {
    most = Math.max(most, ++together);
    setTimeout(() => (together--, accept(response)), 10);
  };
  assert.deepEqual(pictures().pick(conversationId, [image("1"), image("大", 101)]), { tooMany: false, tooLarge: true });
  assert.deepEqual(pictures().pick(conversationId, [image("2"), image("3"), image("4")]), { tooMany: true, tooLarge: false });
  assert.deepEqual(tray().map((picture) => picture.file.name), ["1", "2", "3"]);
  await until(() => tray().every((picture) => picture.attachmentId));
  assert.deepEqual([most, uploads, types[0]], [1, 3, "image/png"]);
});

test("以前的服务端没说最多几张：一句一张", () => {
  useClientConfig.setState({ config: { limits: { attachment_max_bytes: 100 } } as ClientConfig });
  assert.equal(pictures().pick(conversationId, [image("1"), image("2")]).tooMany, true);
  assert.equal(tray().length, 1);
});

test("挪、删照现在的顺序发；只发图也行，发成了图放掉", async () => {
  pictures().pick(conversationId, [image("1"), image("2"), image("3")]);
  await until(() => tray().every((picture) => picture.attachmentId));
  const [first, second, third] = tray().map((picture) => picture.attachmentId);
  pictures().move(conversationId, 2, 0);
  pictures().move(conversationId, 2, 3); // 已经在最后，不动
  pictures().remove(conversationId, tray()[1].key);
  await useChat.getState().send(conversationId, "");
  assert.deepEqual(bodies, [{ text: "", attachments: [third, second] }]);
  assert.ok(first);
  assert.deepEqual([thread().live, thread().turns[0].attachments, Object.keys(pictures().known)], [null, [third, second], []]);
});

test("一张没传成不耽误别的；点了发送也不发，字和图放回输入框；重试以后再发，传好的不再传", async () => {
  const refuseSecond = (response: ServerResponse) => (types.length === 2 ? problem(response, 400, "validation_failed", "读不出这张图") : accept(response));
  onUpload = refuseSecond;
  pictures().pick(conversationId, [image("1"), image("2"), image("3")]);
  await useChat.getState().send(conversationId, "看看");
  assert.deepEqual(bodies, []);
  assert.deepEqual([thread().live, thread().returned?.text, thread().returned?.code], [null, "看看", null]);
  assert.match(thread().returned?.message ?? "", /没传成/);
  assert.deepEqual(tray().map((picture) => picture.trouble), [null, "读不出这张图", null]);
  onUpload = accept;
  pictures().retry(tray()[1].key);
  await until(() => tray().every((picture) => picture.attachmentId));
  assert.equal(types.length, 4);
  await useChat.getState().send(conversationId, "看看");
  assert.deepEqual(bodies, [{ text: "看看", attachments: ["a1", "a3", "a2"] }]);
});

test("服务端说第几张不行：标在那一张上，要重新传；别的原因（上一句还在答）图都留着、不用再传", async () => {
  pictures().pick(conversationId, [image("1"), image("2")]);
  onMessage = (response) => problem(response, 400, "validation_failed", "请求里有写得不对的", [{ detail: "这张图已经没有了，请重新传", pointer: "#/attachments/1" }]);
  await useChat.getState().send(conversationId, "看看");
  assert.deepEqual(tray().map((picture) => [picture.attachmentId, picture.trouble]), [["a1", null], [null, "这张图已经没有了，请重新传"]]);
  assert.equal(thread().returned?.code, "validation_failed");
  pictures().retry(tray()[1].key);
  onMessage = (response) => problem(response, 409, "conflict", "上一句还在答");
  await useChat.getState().send(conversationId, "看看");
  assert.deepEqual([tray().map((picture) => picture.attachmentId), thread().returned?.message, uploads], [["a1", "a3"], "上一句还在答", 3]);
});

test("图还没传完就按停止：话不发了，字和图放回输入框，图接着传", async () => {
  let finish: () => void = () => undefined;
  onUpload = (response) => void (finish = () => accept(response));
  pictures().pick(conversationId, [image("1")]);
  const ended = useChat.getState().send(conversationId, "看看");
  await until(() => types.length === 1);
  assert.equal(tray().length, 0); // 跟着这一句走了
  await useChat.getState().stop(conversationId);
  await ended;
  assert.deepEqual([thread().live, thread().returned, tray().length], [null, { text: "看看", message: null, code: null }, 1]);
  finish();
  await until(() => tray()[0].attachmentId === "a1");
  assert.deepEqual(bodies, []);
});

test("发了以后断了、不知道收到没有：放回输入框时图还在；同样的字、图不一样的一轮不当成这一句", async () => {
  pictures().pick(conversationId, [image("1")]);
  await until(() => !!tray()[0].attachmentId);
  onMessage = (response) => {
    store({ text: "看看", attachments: ["别的图"] });
    response.destroy();
  };
  await useChat.getState().send(conversationId, "看看");
  assert.equal(thread().live?.failure?.kind, "unsure");
  useChat.getState().takeBack(conversationId);
  assert.deepEqual([thread().live, thread().returned?.text, tray()[0].attachmentId], [null, "看看", "a1"]);
});

test("新对话：选了先不传，对话建好搬过去再传", async () => {
  pictures().pick(newConversationTray, [image("1")]);
  await new Promise((resolve) => setTimeout(resolve, 20));
  assert.deepEqual([types.length, tray(newConversationTray).length], [0, 1]);
  await useChat.getState().start(false);
  pictures().carry(conversationId);
  await useChat.getState().send(conversationId, "看看");
  assert.deepEqual([bodies[0].attachments, tray(newConversationTray)], [["a1"], []]);
});
