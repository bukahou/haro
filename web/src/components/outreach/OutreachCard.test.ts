import assert from "node:assert/strict";
import { after, test } from "node:test";

import type { Outreach, OutreachTarget } from "@/api/generated/model";

import { openBrowser } from "../../testing/browser.ts";
import { outreachOf, targetOf } from "../../testing/outreach.ts";

const browser = await openBrowser();
const { createElement } = await import("react");
const { render, wordsOf } = await import("../../testing/render.ts");
const { OutreachCard } = await import("./OutreachCard.tsx");
const { openingOf, seqOfAnchor, turnAnchor } = await import("./target.ts");
const { draftOf, inputOf, newDraft } = await import("../calendar/EventForm.tsx");
after(() => browser.close());

const html = (more: Partial<Outreach> = {}, place: { listed?: boolean; seq?: number } = {}) =>
  render(createElement(OutreachCard, { outreach: outreachOf("o1", more), text: "十点看牙医", ...place }));
const words = (...of: Parameters<typeof html>) => wordsOf(html(...of));

test("点了去哪：日程带上是哪一次，要办的只有一件时去那一件；不认识的、没给编号的不能点", () => {
  const pages: [OutreachTarget | undefined, string | undefined][] = [
    [targetOf("calendar_event", { event_id: "a/b", occurrence_start: "2026-12-24T01:00:00Z" }), "/calendar/event/a%2Fb?occurrence=2026-12-24T01%3A00%3A00Z"],
    [targetOf("calendar_event", { event_id: "ev1" }), "/calendar/event/ev1"],
    [targetOf("calendar_event"), undefined], // 很早以前定的提醒，没有日程
    [targetOf("todos", { todo_id: 7 }), "/todos/7"],
    [targetOf("todos"), "/todos"],
    [targetOf("research_task", { research_task_id: 3 }), "/me/research/3"],
    [targetOf("research_task"), undefined],
    [targetOf("briefing", { briefing_edition: "morning" }), "/outreach?briefing=morning"],
    [targetOf("briefing"), undefined], // 以前某一天的
    [targetOf("receipts"), "/expenses/new"],
    [targetOf("watch", { watch_id: 12 }), "/me/watches/12"],
    [targetOf("watch"), undefined],
    [targetOf("expense_summary", { expense_month: "2026-12", expense_category: "dining" }), "/expenses/stats?month=2026-12&category=dining"],
    [targetOf("expense_summary", { expense_month: "2026-11" }), "/expenses/stats?month=2026-11"],
    [targetOf("fixed_costs"), "/expenses/fixed"],
    [targetOf("data_export"), "/me/export"],
    [targetOf("service_alerts", { service_alert_id: 12 }), "/me/admin/service-alerts/12"],
    [targetOf("service_alerts"), "/me/admin/service-alerts"],
    [targetOf("以后加的", { event_id: "ev1" }), undefined],
    [undefined, undefined],
  ];
  for (const [target, page] of pages) assert.equal(openingOf(target)?.href, page, JSON.stringify(target));
  assert.deepEqual([seqOfAnchor(`#${turnAnchor(12)}`), seqOfAnchor("#card-act_1"), seqOfAnchor("#turn-x"), seqOfAnchor("")], [12, null, null, null]);
});

test("平常的一条：哪一类、说了什么、点了去哪；没看过的标出来；清单里能去对话里看", () => {
  assert.match(words(), /^提醒 新的 .*十点看牙医 看日程$/);
  assert.ok(!words({ seen: true }).includes("新的"));
  assert.match(html({}, { seq: 9 }), /id="turn-9"/); // 对话里：别处点过来时翻到这里
  const listed = html({}, { seq: 9, listed: true });
  assert.ok(listed.includes('href="/chat/voice#turn-9"') && !listed.includes('id="turn-9"'));
});

test("盯邮箱告诉他的：发件人和标题另外列在下面；点了去那一件", () => {
  const letter = { kind: "watch", kind_label: "盯着的有变化", target: targetOf("watch", { watch_id: 12 }), owner_lines: ["房东：退租", "房东：钥匙"] };
  assert.match(words(letter), /十点看牙医 房东：退租 房东：钥匙 看这一件$/);
  assert.ok(html(letter).includes('href="/me/watches/12"') && !html().includes("<ul"));
});

test("要紧的三种状态：写服务端给的字；能不能点「知道了」只看 can_acknowledge；说过第二遍的写时间", () => {
  assert.match(words({ important: true, answer: "waiting", answer_label: "等你应", can_acknowledge: true }), /等你应 知道了 看日程$/);
  assert.match(words({ important: true, answer: "unconfirmed", answer_label: "没确认", can_acknowledge: true, said_again_at: "2026-12-23T00:05:00Z" }), /没确认 .*又提醒了一遍 知道了 看日程$/);
  const done = words({ important: true, answer: "acknowledged", answer_label: "应过了" });
  assert.ok(done.includes("应过了") && !done.includes("知道了"), done);
});

test("没见过的种类、要去的地方、状态：照服务端给的名字显示，不能点的没有按钮；少了字段也不坏", () => {
  const strange = html({ kind: "以后加的", kind_label: "花多了", target: targetOf("以后加的"), important: true, answer: "以后加的", answer_label: "转给别人了" });
  assert.match(wordsOf(strange), /^花多了 .*十点看牙医 转给别人了$/);
  assert.doesNotMatch(strange, /<a |<button/);
  assert.match(words({ target: undefined, answer: undefined, answer_label: undefined } as never), /十点看牙医$/);
});

test("日程的「要紧」：读出来、存回去都带着；新建的不要紧；以前的服务端没给的当成不要紧", () => {
  const event = { title: "吃药", start: "2026-12-24T01:00:00Z", end: "2026-12-24T01:10:00Z", all_day: false, rrule: null, alerts: [0], alert_terminal: true, alert_phone: true, location: "", notes: "" };
  const important = (more: object) => inputOf(draftOf({ ...event, ...more } as never, event.start, event.end)).important;
  assert.deepEqual([important({ important: true }), important({ important: false }), important({}), inputOf(newDraft("2026-12-24")).important], [true, false, false, false]);
});
