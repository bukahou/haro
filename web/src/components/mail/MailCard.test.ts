import assert from "node:assert/strict";
import { after, beforeEach, mock, test } from "node:test";

import type { Mail } from "@/api/generated/model";

import { openBrowser } from "../../testing/browser.ts";
import { mailOf, recipientOf } from "../../testing/mail.ts";

const browser = await openBrowser();
const { createElement } = await import("react");
const { render, wordsOf } = await import("../../testing/render.ts");
const { useMails } = await import("../../stores/mails.ts");
const { MailCard } = await import("./MailCard.tsx");
after(() => browser.close());

// 写日子时，今天的只写时刻、今年的不写年份：把「现在」定在原信的第二天
mock.timers.enable({ apis: ["Date"], now: new Date("2026-12-21T06:20:00Z") });
after(() => mock.timers.reset());

// 服务端渲染取的是 store 最初的样子（zustand 的 getInitialState）：把要的几项写进去
const setStore = (state: object) => Object.assign(useMails.getInitialState(), { known: {}, acting: {}, troubles: {}, drafts: {}, ...state });
beforeEach(() => void setStore({}));

const html = (more: Partial<Mail> = {}, page = false) => render(createElement(MailCard, { mail: mailOf("m1", more), page }));
const words = (more: Partial<Mail> = {}, page = false) => wordsOf(html(more, page));
const buttons = (more: Partial<Mail> = {}) => [...html(more).matchAll(/<(?:button|a)[^>]*>(.*?)<\/(?:button|a)>/gs)].map(([, inside]) => wordsOf(inside));

test("等着点的：收件人的完整地址、标出来的、抄送、标题、全文、谁提的、几点前有效；按钮上写着发给谁", () => {
  const long = "一段很长的正文。".repeat(200);
  const shown = words({
    body: long, cc: [recipientOf("legal@example.org", { marks: [{ kind: "not_in_original", label: "原信里没有这个人" }] })],
    to: [recipientOf("tanaka@examp1e.com", { name: "田中", marks: [{ kind: "looks_like", label: "看起来像 tanaka@example.com，地址不一样" }, { kind: "以后加的", label: "以后加的标记" }] })],
    notices: ["写这封的时候，haro 看过别人写的内容。"], reply_to: { subject: "合同", from: { address: "tanaka@example.com", name: "田中" }, sent_at: "2026-12-20T00:30:00Z", url: null },
  });
  for (const part of ["等你点发送 你刚才说的 · haro 写的，15:20", "tanaka@ examp1e.com 田中", "看起来像 tanaka@example.com，地址不一样", "以后加的标记", "抄送 legal@ example.org", "原信里没有这个人", "标题 周末", "回的是 合同 tanaka@ example.com 田中 12/20",
    "haro 看过别人写的内容", long, "发给 tanaka@examp1e.com 等 2 人", "改一下", "不要了", "15:30 前没点就作废；发出去就收不回来了", "上面标了要留意的"]) assert.ok(shown.includes(part), `没有「${part}」：${shown.slice(0, 900)}`);
  assert.ok(!shown.includes("看全文")); // 要点头的一定给全文
  assert.ok(!words().includes("上面标了要留意的")); // 没有标的、短的不提
});

test("每种状态能点什么只看接口给的；不认识的状态照样显示", () => {
  assert.deepEqual(buttons(), ["发给 wang@example.com", "改一下", "不要了"]);
  assert.deepEqual(buttons({ state: "failed", state_note: "连不上邮箱，没有发。" }), ["再拿出来看看", "改一下"]);
  assert.match(words({ state: "failed", state_note: "连不上邮箱，没有发。" }), /没发出去 .* 连不上邮箱，没有发。.*先回到等你点发送，不会直接发/);
  assert.deepEqual(buttons({ state: "expired" }), ["再拿出来看看", "改一下"]);
  assert.deepEqual(buttons({ state: "sent", mail_url: "https://mail.example.com/m1" }), ["看全文", "在邮箱里看"]);
  assert.deepEqual(buttons({ state: "unknown", state_note: "先去「已发送」里看一眼", mail_url: "https://mail.example.com/sent" }), ["看全文", "去邮箱看"]); // 没有再发一次
  assert.deepEqual(buttons({ state: "sent", mail_url: "javascript:alert(1)" }), ["看全文"]);
  assert.match(words({ state: "以后加的", state_label: "排着队呢", can_send: false, can_edit: false, can_discard: false }), /^排着队呢/);
});

test("还留着要填的空：写明为什么、没有发送的按钮，能改、能不要；几点前有效照写，不写「发出去就收不回来」", () => {
  const blanks = { can_send: false, state_note: "还有要你填的空：「[电话]」。改好了才能发。", notices: ["这几处你没说过，看一眼：「今天会交接好」"] };
  assert.deepEqual(buttons(blanks), ["改一下", "不要了"]);
  const shown = words(blanks);
  for (const part of ["等你点发送", "还有要你填的空：「[电话]」。改好了才能发。", "「今天会交接好」", "15:30 前没点就作废"]) assert.ok(shown.includes(part), `没有「${part}」：${shown}`);
  assert.ok(!shown.includes("收不回来"));
});

test("发过的、不要了的在对话里先给几行，单独那一页一直给全文；有了新的一版的只留一行，一样都不能点", () => {
  assert.ok(words({ state: "sent" }).includes("看全文"));
  assert.ok(!words({ state: "sent" }, true).includes("看全文"));
  const old = words({ state: "superseded", can_send: false });
  assert.match(old, /^有新的一版了 · 周末 看这一版$/);
});

test("点了发送：马上没有发送、改、不要的按钮，写着发给谁；断了写不知道，也没有", () => {
  setStore({ acting: { m1: "send" } });
  assert.deepEqual(buttons(), []);
  assert.match(words(), /^正在发 .*正在发给 wang@example\.com…….*关掉这一页也会发完/);
  setStore({ acting: { m1: "send" }, troubles: { m1: { kind: "unsure", step: "send" } } });
  assert.deepEqual(buttons(), ["现在就看看"]);
  assert.match(words(), /^还不知道发出去没有 .*看清楚之前不会再发一次/);
  assert.ok(!words().includes("正在发给"));
  setStore({});
  assert.deepEqual(buttons({ state: "sending", can_send: false, can_edit: false, can_discard: false }), []); // 别的窗口点的
});

test("别处改过、发过了：显示的是最新的那一份，不是跟着对话给的那份", () => {
  setStore({ known: { m1: { mail: mailOf("m1", { version: 2, body: "改过的", written_label: "你改的，15:22" }), read: 1 } } });
  assert.match(words(), /你改的，15:22.*改过的 第 2 版，共 2 版 发给/);
  setStore({ known: { m1: { mail: mailOf("m1", { state: "sent" }), read: 1 } } });
  assert.match(words(), /^发出去了/);
  assert.match(words({ state: "superseded" }), /^有新的一版了/);
});

test("正在改：框里是他写的，没动过的是最新的；别处改过了两份都看得到、先不能存；别处发了的写明没存、给他复制", () => {
  const base = mailOf("m1");
  const draft = { base, touched: { body: "我写的" }, message: null, problems: {} };
  setStore({ drafts: { m1: draft } });
  assert.match(html(), /<textarea[^>]*>我写的<\/textarea>/);
  assert.match(html(), /value="wang@example\.com"/);
  assert.ok(!words().includes("发给"));
  setStore({ drafts: { m1: draft }, known: { m1: { mail: mailOf("m1", { version: 2, body: "别处写的", subject: "别处的标题", written_label: "haro 写的，15:40" }), read: 1 } } });
  assert.match(words(), /在别处改过了（haro 写的，15:40）.*正文在别处改成了： 别处写的 接着改我的 不要我的，看新的/);
  assert.match(html(), /<textarea[^>]*>我写的<\/textarea>/);
  assert.match(html(), /value="别处的标题"/);
  assert.match(html(), /<button type="submit"[^>]*disabled/);
  setStore({ drafts: { m1: draft }, known: { m1: { mail: mailOf("m1", { state: "sent" }), read: 1 } } });
  assert.match(words(), /改到一半，这一封在别处处理过了：发出去了。你改的没有存。 我写的 复制我写的正文 知道了/);
  assert.ok(!html().includes("<textarea"));
});

test("哪一项不对写在那一行下面；整体的说明写在下面", () => {
  const draft = { base: mailOf("m1"), touched: { to: ["li"] }, message: "请求的内容不对", problems: { "/to/0/address": "要写完整的邮箱地址" } };
  setStore({ drafts: { m1: draft } });
  assert.ok(words().includes("要写完整的邮箱地址") && !words().includes("请求的内容不对"));
  setStore({ drafts: { m1: { ...draft, message: "今天改得太多了", problems: {} } } });
  assert.ok(words().includes("今天改得太多了"));
});
