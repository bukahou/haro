import assert from "node:assert/strict";
import type { IncomingMessage, ServerResponse } from "node:http";
import { after, beforeEach, test } from "node:test";

import type { AnswerTier, ClientConfig, Conversation, Turn } from "@/api/generated/model";

import { openBrowser } from "../testing/browser.ts";
import { until } from "../testing/until.ts";

const browser = await openBrowser();
const { createElement } = await import("react");
const { render, wordsOf } = await import("../testing/render.ts");
const { useSession } = await import("../auth/session.ts");
const { useClientConfig } = await import("./clientConfig.ts");
const { useChat } = await import("./chat.ts");
const { useConversations } = await import("./conversations.ts");
const { useDraftConversations } = await import("./draftConversations.ts");
const { useFiles } = await import("./files.ts");
const { usePictures } = await import("./pictures.ts");
const { newConversationTray } = await import("./uploadTrays.ts");
const { FileList } = await import("../components/chat/FileTray.tsx");
const { SentFiles } = await import("../components/chat/Files.tsx");
const { ConversationList } = await import("../components/chat/ConversationList.tsx");
after(() => browser.close());

const file = (name: string, bytes = 10) => new File([new Uint8Array(bytes)], name, { type: "application/pdf" });
const json = (response: ServerResponse, body: unknown, status = 200) => void response.writeHead(status, { "Content-Type": "application/json" }).end(JSON.stringify(body));
const problem = (response: ServerResponse, status: number, code: string, detail: string, errors?: object[]) => json(response, { code, title: "x", status, detail, errors }, status);

let conversationId = "";
let created: Record<string, unknown>[] = []; // 建了几条对话
let bodies: Record<string, unknown>[] = []; // 说的几句
let uploads: { conversation: string; name: string | null }[] = [];
let stored: Record<string, Turn[]> = {};
const cleared = new Set<string>(); // 服务端已经没有的对话（一句都没说过、满一天清掉了的）
let onUpload: (response: ServerResponse, request: IncomingMessage) => void;
let onMessage: (response: ServerResponse, conversation: string) => void;

const uploaded = (name: string, id = `f${uploads.length}`) => ({
  file_id: id, name, kind: "pdf", size_label: "12 页", pages: 12, preview: null,
  cost_notes: [{ tier: "daily", label: "发出去大约 5 日元" }, { tier: "hard", label: "发出去大约 40 日元" }],
  history_note: null,
});
const accept = (response: ServerResponse) => json(response, uploaded(uploads.at(-1)?.name ?? ""), 201);
const answer = (response: ServerResponse, conversation: string) => {
  const body = bodies.at(-1) as { text: string; files?: string[]; attachments?: string[] };
  const turns = (stored[conversation] ??= []);
  turns.push({ seq: turns.length + 1, at: null, said: body.text, attachments: body.attachments ?? [], files: (body.files ?? []).map((id) => ({ file_id: id, name: "x", kind: "pdf", size_label: "12 页" })), reply: [{ type: "text", text: "看了" }] });
  response.writeHead(200, { "Content-Type": "text/event-stream" });
  response.end(`data: {"type":"started","turn_id":"t1"}\n\ndata: {"type":"done","status":"completed"}\n\n`);
};
const conversationOf = (id: string, more: Partial<Conversation> = {}): Conversation => ({ conversation_id: id, kind: "chat", title: null, incognito: false, last_text: null, updated_at: null, tier: "daily", ...more });

beforeEach(() => {
  conversationId = crypto.randomUUID();
  [created, bodies, uploads, stored, onUpload, onMessage] = [[], [], [], {}, accept, answer];
  cleared.clear();
  useFiles.setState({ known: {}, trays: {} });
  usePictures.setState({ known: {}, trays: {} });
  useDraftConversations.setState({ drafts: {} });
  useConversations.setState({ list: [], error: null });
  useClientConfig.setState({ config: { features: { files: true }, limits: { message_max_files: 3, file_max_bytes: 100, message_max_attachments: 3, attachment_max_bytes: 100 } } as ClientConfig });
  useSession.getState().signIn({ accessToken: "a", refreshToken: "r" });
  browser.serve((request, body, response) => {
    const { pathname, searchParams } = new URL(request.url ?? "", "http://x");
    const conversation = decodeURIComponent(pathname.split("/")[4] ?? "");
    if (request.method === "PATCH") return json(response, conversationOf(conversation, JSON.parse(body)));
    if (request.method !== "POST" && !pathname.endsWith("/turns")) return json(response, []);
    if (cleared.has(conversation)) return problem(response, 404, "not_found", "找不到这项内容。");
    if (request.method !== "POST") return json(response, { turns: stored[conversation] ?? [], answering: false, next_before: null, next_after: null });
    if (pathname.endsWith("/files")) {
      uploads.push({ conversation, name: searchParams.get("name") });
      return onUpload(response, request);
    }
    if (pathname.endsWith("/attachments")) return json(response, { attachment_id: "a1", width: 1, height: 1 }, 201);
    if (pathname.endsWith("/conversations")) {
      created.push(JSON.parse(body));
      return json(response, conversationOf(`c${created.length}`, JSON.parse(body)), 201);
    }
    bodies.push(JSON.parse(body));
    onMessage(response, conversation);
  });
});

const files = () => useFiles.getState();
const tray = (name = conversationId) => (files().trays[name] ?? []).map((key) => files().known[key]);
const ready = (name = conversationId) => until("都传好", () => tray(name).length > 0 && tray(name).every((picked) => picked.uploaded));
const thread = (id = conversationId) => useChat.getState().threads[id];
const shown = (tier: AnswerTier = "daily") => render(createElement(FileList, { files: tray(), tier, onDrop: () => undefined, onRetry: () => undefined }));

test("选了马上传，一次传一份，带着名字；太大的、多出来的不加，说得出是哪一种，上限照接口给的", async () => {
  let together = 0;
  let most = 0;
  onUpload = (response) => {
    most = Math.max(most, ++together);
    setTimeout(() => (together--, accept(response)), 10);
  };
  assert.deepEqual(files().pick(conversationId, [file("合同 1.pdf"), file("大.pdf", 101)]), { tooMany: false, tooLarge: true });
  assert.deepEqual(files().pick(conversationId, [file("2"), file("3"), file("4")]), { tooMany: true, tooLarge: false });
  await ready();
  assert.deepEqual([most, uploads.map((upload) => upload.name)], [1, ["合同 1.pdf", "2", "3"]]);
  useClientConfig.setState({ config: { limits: {} } as ClientConfig }); // 没开收文件的服务端
  assert.deepEqual([files().pick("别的", [file("1")]), tray("别的")], [{ tooMany: true, tooLarge: false }, []]);
});

test("传好的写几页、这一句要用的那一档大约多少钱，换档跟着换；没有那一档的价钱就不写；文字文件写开头", async () => {
  onUpload = (response) => json(response, { ...uploaded("表.csv"), kind: "text", size_label: "20 字", preview: "氏名,金額" }, 201);
  files().pick(conversationId, [file("表.csv")]);
  assert.match(wordsOf(shown()), /表\.csv .*传好 0 \/ 1 份/);
  assert.match(shown(), /不传了：表\.csv/);
  await ready();
  assert.equal(wordsOf(shown()), "表.csv 20 字 发出去大约 5 日元 开头：氏名,金額 传好了，点了发送 haro 才看得到");
  assert.match(wordsOf(shown("hard")), /发出去大约 40 日元/);
  assert.match(wordsOf(shown("以后加的" as AnswerTier)), /发出去大约 5 日元/); // 不认识的一档当成日常（契约）
  useFiles.setState((state) => ({ known: Object.fromEntries(Object.entries(state.known).map(([key, picked]) => [key, { ...picked, uploaded: { ...picked.uploaded!, cost_notes: [] } }])) }));
  assert.equal(wordsOf(shown()), "表.csv 20 字 开头：氏名,金額 传好了，点了发送 haro 才看得到");
});

test("只发文件也行，照顺序带编号；发成了放掉；记录里写着名字、能取回", async () => {
  files().pick(conversationId, [file("1"), file("2")]);
  await ready();
  await useChat.getState().send(conversationId, "");
  assert.deepEqual(bodies, [{ text: "", files: ["f1", "f2"] }]);
  assert.deepEqual([thread().live, thread().turns.length, files().known], [null, 1, {}]);
  const page = render(createElement(SentFiles, { files: thread().turns[0].files }));
  assert.equal(wordsOf(page), "x 12 页 x 12 页");
  assert.match(page, /aria-label="取回：x"/);
  assert.equal(render(createElement(SentFiles, { files: undefined })), ""); // 以前的服务端
});

test("服务端不收：写它说的原因，不给重试，也不耽误后面的；断了的能重试", async () => {
  onUpload = (response) => (uploads.length === 1 ? problem(response, 400, "validation_failed", "这份有 120 页，最多 100 页") : uploads.length === 2 ? void response.destroy() : accept(response));
  files().pick(conversationId, [file("长.pdf"), file("断.pdf"), file("好.pdf")]);
  await until("都有结果", () => tray().every((picked) => picked.done || picked.trouble));
  assert.deepEqual(tray().map((picked) => [picked.trouble, picked.refused, picked.done]), [["这份有 120 页，最多 100 页", true, false], ["连接断了，没收到回答", false, false], [null, false, true]]);
  const page = shown();
  assert.ok(!page.includes("重新传：长.pdf") && page.includes("重新传：断.pdf") && page.includes("去掉：长.pdf"));
  assert.match(wordsOf(page), /没传成的，重试或者去掉才能发$/);
  files().remove(conversationId, tray()[0].key);
  files().retry(tray()[0].key);
  await ready();
  assert.deepEqual(uploads.map((upload) => upload.name), ["长.pdf", "断.pdf", "好.pdf", "断.pdf"]);
});

test("不传了：正在传的停下，后面的接着传；停下的那一份晚到的结果不要", async () => {
  let stopped = false;
  onUpload = (response, request) => {
    if (uploads.length > 1) return accept(response);
    request.socket.once("close", () => (stopped = true));
  };
  files().pick(conversationId, [file("1"), file("2")]);
  await until("开始传", () => uploads.length === 1);
  files().remove(conversationId, tray()[0].key);
  await ready();
  await until("请求停了", () => stopped);
  assert.deepEqual([tray().map((picked) => picked.file.name), Object.keys(files().known).length], [["2"], 1]);
});

test("传到一半去了别的对话：接着传，各在各的那一排；回来还在", async () => {
  let finish: () => void = () => undefined;
  onUpload = (response) => (uploads.length === 1 ? (finish = () => accept(response)) : accept(response));
  files().pick(conversationId, [file("慢的")]);
  files().pick("别的对话", [file("快的")]);
  await ready("别的对话");
  assert.equal(tray()[0].uploaded, null);
  finish();
  await ready();
  assert.deepEqual([tray().map((picked) => picked.uploaded?.name), tray("别的对话").map((picked) => picked.uploaded?.name)], [["快的"], ["快的"]]); // 假服务端写的是最近一次的名字
  assert.deepEqual(uploads.map((upload) => upload.conversation), [conversationId, "别的对话"]);
});

test("发的时候说第几份不在了：标在那一份上，要重新传；图、别的文件不受影响；重传以后发得出去", async () => {
  usePictures.getState().pick(conversationId, [new File([new Uint8Array(3)], "图", { type: "image/png" })]);
  files().pick(conversationId, [file("1"), file("2")]);
  await ready();
  onMessage = (response) => problem(response, 400, "validation_failed", "请求里有写得不对的", [{ detail: "这份文件已经没有了，要重新选", pointer: "#/files/1" }]);
  await useChat.getState().send(conversationId, "看看");
  assert.deepEqual(tray().map((picked) => [picked.done, picked.trouble]), [[true, null], [false, "这份文件已经没有了，要重新选"]]);
  assert.match(thread().returned?.message ?? "", /没传成/);
  assert.equal(usePictures.getState().trays[conversationId].length, 1);
  files().retry(tray()[1].key);
  await ready();
  onMessage = answer;
  await useChat.getState().send(conversationId, "看看");
  assert.deepEqual(bodies.at(-1), { text: "看看", attachments: ["a1"], files: ["f1", "f3"] });
  assert.equal(thread().live, null);
});

test("发了以后断了：同样的字、文件不一样的一轮不当成这一句；放回输入框时文件还在", async () => {
  files().pick(conversationId, [file("1")]);
  await ready();
  onMessage = (response, conversation) => {
    stored[conversation] = [{ seq: 1, at: null, said: "看看", attachments: [], files: [], reply: [] }];
    response.destroy();
  };
  await useChat.getState().send(conversationId, "看看");
  assert.equal(thread().live?.failure?.kind, "unsure");
  useChat.getState().takeBack(conversationId);
  assert.deepEqual([thread().live, tray()[0].uploaded?.file_id], [null, "f1"]);
});

test("还有没发出去的文件时，刷新、关掉浏览器先问一句；发出去了、去掉了、登出了的不问", async () => {
  assert.equal(browser.leave(), false);
  files().pick(conversationId, [file("1")]);
  assert.equal(browser.leave(), true);
  await ready();
  await useChat.getState().send(conversationId, "看看");
  assert.equal(browser.leave(), false);
  files().pick(conversationId, [file("2")]);
  useSession.getState().signOut();
  assert.equal(browser.leave(), false);
  useSession.getState().signIn({ accessToken: "a", refreshToken: "r" });
  files().remove(conversationId, tray()[0].key);
  assert.equal(browser.leave(), false);
});

// ---------- 新对话：发之前要看得到几页，先悄悄建好一条 ----------

const drafts = () => useDraftConversations.getState();
const pickInNew = async (kind: "usual" | "incognito", ...picked: File[]) => {
  if (picked.length) files().pick(newConversationTray, picked);
  const [draft] = await Promise.all([drafts().open(kind), drafts().open(kind)]); // 连着要两次只建一条
  files().aim(newConversationTray, draft.conversation_id);
  await ready(newConversationTray);
};

test("新对话里选了文件：先建好一条传到里面，不在列表里露出来；发第一句用的就是它，选了难题的先换好", async () => {
  await pickInNew("usual", file("1"));
  assert.deepEqual([created, uploads.map((upload) => upload.conversation)], [[{ incognito: false }], ["c1"]]);
  const list = () => {
    Object.assign(useConversations.getInitialState(), { list: [conversationOf("c1"), conversationOf("c0", { title: "以前的" })] }); // 渲染成 HTML 时 zustand 交出的是最初的状态
    Object.assign(useDraftConversations.getInitialState(), { drafts: drafts().drafts });
    return wordsOf(render(createElement(ConversationList, { activeId: null, filter: "" })));
  };
  assert.ok(list().includes("以前的") && !list().includes("新对话"), list());
  const conversation = await useChat.getState().start(false, "hard", await drafts().claim("usual"));
  assert.deepEqual([conversation.conversation_id, conversation.tier, created.length], ["c1", "hard", 1]);
  files().carry("c1");
  drafts().close("c1");
  assert.deepEqual([tray(newConversationTray), uploads.length], [[], 1]); // 不用再传一遍
  await useChat.getState().send("c1", "看看");
  assert.deepEqual(bodies, [{ text: "看看", files: ["f1"] }]);
  assert.ok(list().includes("新对话"), list());
});

test("选了文件才打开无痕：改传到无痕的那一条里，发的是那边的编号", async () => {
  await pickInNew("usual", file("1"));
  await pickInNew("incognito");
  assert.deepEqual([created, uploads.map((upload) => upload.conversation)], [[{ incognito: false }, { incognito: true }], ["c1", "c2"]]);
  const conversation = await useChat.getState().start(true, "daily", await drafts().claim("incognito"));
  files().carry(conversation.conversation_id);
  await useChat.getState().send(conversation.conversation_id, "看看");
  assert.deepEqual([conversation.conversation_id, bodies], ["c2", [{ text: "看看", files: ["f2"] }]]);
});

test("先建好的那一条别处已经说过话了（复制出来的标签页）：不接着用，另建一条，文件重新传", async () => {
  await pickInNew("usual", file("1"));
  stored.c1 = [{ seq: 1, at: null, said: "别处说的", reply: [] }];
  const claimed = await drafts().claim("usual");
  assert.deepEqual([claimed, drafts().drafts], [undefined, {}]);
  const conversation = await useChat.getState().start(false, "daily", claimed);
  files().carry(conversation.conversation_id);
  await useChat.getState().send(conversation.conversation_id, "看看"); // 等传好了才说
  assert.deepEqual([conversation.conversation_id, bodies], ["c2", [{ text: "看看", files: ["f2"] }]]);
});

test("先建好的那一条放了一天、服务端清掉了：不接着用，另建一条，文件重新传", async () => {
  await pickInNew("usual", file("1"));
  cleared.add("c1");
  const conversation = await useChat.getState().start(false, "daily", await drafts().claim("usual"));
  files().carry(conversation.conversation_id);
  await useChat.getState().send(conversation.conversation_id, "看看");
  assert.deepEqual([conversation.conversation_id, uploads.map((upload) => upload.conversation), bodies], ["c2", ["c1", "c2"], [{ text: "看看", files: ["f2"] }]]);
});

test("改传别处：服务端说不收的那一份不再问一遍，断了的重新传", async () => {
  onUpload = (response) => (uploads.length === 1 ? problem(response, 400, "validation_failed", "这份 PDF 加了密码") : uploads.length === 2 ? void response.destroy() : accept(response));
  files().pick(conversationId, [file("锁着.pdf"), file("断.pdf")]);
  await until("都有结果", () => tray().every((picked) => picked.trouble));
  files().aim(conversationId, "另一条");
  await until("断了的传好", () => tray()[1].done);
  assert.deepEqual([tray()[0].trouble, uploads.length], ["这份 PDF 加了密码", 3]);
});
