import assert from "node:assert/strict";
import { after, beforeEach, test } from "node:test";

import type { Briefing, BriefingSetting } from "@/api/generated/model";

import { briefingOf, briefingSettingOf } from "../../testing/briefing.ts";
import { openBrowser } from "../../testing/browser.ts";
import { outreachOf, targetOf } from "../../testing/outreach.ts";

const browser = await openBrowser();
const { createElement } = await import("react");
const { render, wordsOf } = await import("../../testing/render.ts");
const { useBriefings } = await import("../../stores/briefings.ts");
const { useOutreach } = await import("../../stores/outreach.ts");
const { useOutreachSettings } = await import("../../stores/outreachSettings.ts");
const { BriefingView, isRead, TodaysBriefings } = await import("./TodaysBriefings.tsx");
const { OutreachCard } = await import("../outreach/OutreachCard.tsx");
after(() => browser.close());

const initial = useBriefings.getInitialState(); // 渲染成 HTML 时 zustand 交出的是最初的状态：直接改它
beforeEach(() => void Object.assign(initial, { today: {}, errors: {}, unfolded: {} }));

const html = (briefing: Briefing | null, setting: Partial<BriefingSetting> = {}, opened: string | null = null) => {
  initial.today = briefing ? { [briefing.edition]: briefing } : {};
  return render(createElement(BriefingView, { setting: briefingSettingOf(setting), opened }));
};
const words = (...of: Parameters<typeof html>) => wordsOf(html(...of));
const body = "今天的安排 10:00 看牙医 还有 2 件 天气 要带伞，降水概率 70%";

test("已经出了的：按节列，点得开的行是链接，点不了的（天气）是文字，太多的写还有几件", () => {
  const shown = html(briefingOf());
  assert.equal(wordsOf(shown), `早上的简报 12月23日 · 每天 07:00 出 ${body}`);
  assert.deepEqual([...shown.matchAll(/<a [^>]*href="([^"]*)"/g)].map(([, href]) => href), ["/calendar/event/ev1?occurrence=2026-12-23T01%3A00%3A00Z"]);
  assert.match(shown, /<button[^>]*aria-expanded="true"/);
});

test("还没出的收着；自己点开、收起过的照他的；点名要看的只展开那一份，关着的也看得到", () => {
  const early = briefingOf({ outreach_id: null });
  assert.equal(words(early), "早上的简报 12月23日 · 每天 07:00 出");
  initial.unfolded = { "morning 2026-12-23": true };
  assert.ok(words(early).endsWith(body));
  initial.unfolded = { "morning 2026-12-23": false };
  assert.ok(!words(briefingOf()).includes("看牙医"));
  initial.unfolded = {};
  assert.ok(!words(briefingOf(), {}, "evening").includes("看牙医"));
  assert.ok(words(early, { enabled: false }, "morning").endsWith(body));
});

test("没有要说的写服务端的那一句，不用点开；关着的写一句、不画内容；还没读到的占着位", () => {
  const empty = html(briefingOf({ sections: [], empty_note: "今天没有要特别说的", outreach_id: null }));
  assert.equal(wordsOf(empty), "早上的简报 12月23日 · 每天 07:00 出 今天没有要特别说的");
  assert.doesNotMatch(empty, /<button/);
  assert.equal(words(briefingOf(), { enabled: false }), "早上的简报 关着，不会自动出");
  assert.match(html(null), /aria-busy="true"/);
});

test("收着的、还没看过的标出来；展开着的不用标", () => {
  const outreach = outreachOf("briefing-2026-12-23-morning", { kind: "briefing", target: targetOf("briefing", { briefing_edition: "morning" }) });
  useOutreach.getInitialState().known = { [outreach.outreach_id]: { outreach, read: 1 } };
  assert.ok(words(briefingOf(), {}, "evening").endsWith("新的"));
  assert.ok(!words(briefingOf()).includes("新的"));
  useOutreach.getInitialState().known = {};
});

test("只取开着的和点名要看的；没开简报的、以前的服务端不占地方；设置没读到时写原因，这一页写过的不再写一遍", () => {
  assert.deepEqual([isRead(briefingSettingOf(), null), isRead(briefingSettingOf({ enabled: false }), null), isRead(briefingSettingOf({ enabled: false }), "morning")], [true, false, true]);
  const settings = useOutreachSettings.getInitialState();
  const panel = (state: object, failure?: string, asked: string | null = null) => {
    Object.assign(settings, { settings: null, error: null }, state);
    return render(createElement(TodaysBriefings, { asked, failure }));
  };
  assert.equal(panel({ settings: { briefings: [] } }), "");
  assert.equal(panel({ settings: {} }), "");
  assert.match(panel({}), /aria-busy="true"/);
  assert.equal(wordsOf(panel({ error: "连接断了" })), "连接断了");
  assert.equal(panel({ error: "连接断了" }, "连接断了"), "");
  initial.today = { morning: briefingOf(), noon: briefingOf({ edition: "noon", title: "中午的简报", sections: [], empty_note: "没有" }) };
  const both = { settings: { briefings: [briefingSettingOf(), briefingSettingOf({ edition: "noon", label: "中午的简报", time: "12:00" })] } };
  assert.match(wordsOf(panel(both)), /^早上的简报 .* 看牙医 .* 中午的简报 12月23日 · 每天 12:00 出 没有$/); // 以后加的一份照样列
  assert.ok(!wordsOf(panel(both, undefined, "noon")).includes("看牙医"));
  assert.equal(panel(both, undefined, "不认得的"), panel(both));
  initial.errors = { morning: "连接断了", noon: "连接断了" }; // 没读成：原因只写一遍，读到过的还在
  assert.match(wordsOf(panel(both)), /看牙医 .* 没有 连接断了$/);
  assert.ok(!wordsOf(panel(both, "连接断了")).includes("连接断了"));
  initial.today = {};
  assert.equal(wordsOf(panel(both)), "早上的简报 每天 07:00 出 中午的简报 每天 12:00 出 连接断了");
  assert.ok(!panel(both).includes("aria-busy"));
});

test("主对话里简报的那一条：今天的能打开；以前某一天的（没有给是哪一份）、页面开着过了零点的只有文字", () => {
  const card = (edition: string | null, id = "briefing-2026-12-23-morning") =>
    render(createElement(OutreachCard, { outreach: outreachOf(id, { kind: "briefing", kind_label: "早晚的简报", target: targetOf("briefing", { briefing_edition: edition }) }), text: "早上的简报" }));
  assert.match(card("morning"), /href="\/outreach\?briefing=morning"[^>]*>打开</);
  assert.ok(!card(null).includes("打开"));
  initial.today = { morning: briefingOf() };
  assert.ok(card("morning").includes("打开"));
  assert.ok(!card("morning", "briefing-2026-12-22-morning").includes("打开"));
  initial.today = { morning: briefingOf({ outreach_id: null }) }; // 过了零点，第二天的还没出
  assert.ok(!card("morning").includes("打开"));
});
