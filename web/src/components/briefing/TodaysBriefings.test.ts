import assert from "node:assert/strict";
import { after, beforeEach, test } from "node:test";

import type { Briefing } from "@/api/generated/model";

import { briefingOf, briefingSettingOf } from "../../testing/briefing.ts";
import { openBrowser } from "../../testing/browser.ts";
import { outreachOf, targetOf } from "../../testing/outreach.ts";

const browser = await openBrowser();
const { createElement } = await import("react");
const { render, wordsOf } = await import("../../testing/render.ts");
const { useBriefings } = await import("../../stores/briefings.ts");
const { useOutreach } = await import("../../stores/outreach.ts");
const { useOutreachSettings } = await import("../../stores/outreachSettings.ts");
const { BriefingView, TodaysBriefings } = await import("./TodaysBriefings.tsx");
const { OutreachCard } = await import("../outreach/OutreachCard.tsx");
after(() => browser.close());

const initial = useBriefings.getInitialState(); // 渲染成 HTML 时 zustand 交出的是最初的状态：直接改它
beforeEach(() => void Object.assign(initial, { today: {}, errors: {}, unfolded: {} }));

const html = (briefing: Briefing | null, opened: string | null = null) => {
  initial.today = briefing ? { [briefing.edition]: briefing } : {};
  return render(createElement(BriefingView, { setting: briefingSettingOf(), opened }));
};
const words = (...of: Parameters<typeof html>) => wordsOf(html(...of));
const body = "今天的安排 10:00 看牙医 还有 2 件 天气 要带伞，降水概率 70%";

test("现在该看的：展开着，按节列，点得开的行是链接，点不了的（天气）是文字，太多的写还有几件", () => {
  const shown = html(briefingOf());
  assert.equal(wordsOf(shown), `早上的简报 12月23日 ${body}`);
  assert.deepEqual([...shown.matchAll(/<a [^>]*href="([^"]*)"/g)].map(([, href]) => href), ["/calendar/event/ev1?occurrence=2026-12-23T01%3A00%3A00Z"]);
  assert.match(shown, /<button[^>]*aria-expanded="true"/);
});

test("不是现在该看的收着，写服务端的那一句；自己点开、收起过的照他的；点名要看的只展开那一份", () => {
  const other = briefingOf({ current: false, state_note: "21:00 出" });
  assert.equal(words(other), "早上的简报 12月23日 · 21:00 出");
  assert.equal(words(briefingOf({ current: false, outreach_id: null, state_note: "关着，不会自动出" })), "早上的简报 12月23日 · 关着，不会自动出");
  initial.unfolded = { "morning 2026-12-23": true };
  assert.ok(words(other).endsWith(body));
  initial.unfolded = { "morning 2026-12-23": false };
  assert.ok(!words(briefingOf()).includes("看牙医"));
  initial.unfolded = {};
  assert.ok(!words(briefingOf(), "evening").includes("看牙医"));
  assert.ok(words(other, "morning").endsWith(body));
});

test("没有要说的展开是服务端的那一句；还没读到的占着位", () => {
  assert.equal(words(briefingOf({ sections: [], empty_note: "今天没有要特别说的", outreach_id: null })), "早上的简报 12月23日 今天没有要特别说的");
  assert.match(html(null), /aria-busy="true"/);
});

test("收着的、还没看过的标出来；展开着的不用标", () => {
  const outreach = outreachOf("briefing-2026-12-23-morning", { kind: "briefing", target: targetOf("briefing", { briefing_edition: "morning" }) });
  useOutreach.getInitialState().known = { [outreach.outreach_id]: { outreach, read: 1 } };
  assert.ok(words(briefingOf({ current: false })).endsWith("新的"));
  assert.ok(!words(briefingOf()).includes("新的"));
  useOutreach.getInitialState().known = {};
});

test("没开简报的、以前的服务端不占地方；设置没读到时写原因，这一页写过的不再写一遍", () => {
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
  initial.today = { morning: briefingOf(), noon: briefingOf({ edition: "noon", title: "中午的简报", sections: [], empty_note: "没有", current: false, state_note: "12:00 出" }) };
  const both = { settings: { briefings: [briefingSettingOf(), briefingSettingOf({ edition: "noon", label: "中午的简报", time: "12:00" })] } };
  assert.match(wordsOf(panel(both)), /^早上的简报 .* 看牙医 .* 中午的简报 12月23日 · 12:00 出$/); // 以后加的一份照样列
  assert.match(wordsOf(panel(both, undefined, "noon")), /^早上的简报 12月23日 中午的简报 .* 没有$/);
  assert.equal(panel(both, undefined, "不认得的"), panel(both));
  initial.errors = { morning: "连接断了", noon: "连接断了" }; // 没读成：原因只写一遍，读到过的还在
  assert.match(wordsOf(panel(both)), /看牙医 .* 12:00 出 连接断了$/);
  assert.ok(!wordsOf(panel(both, "连接断了")).includes("连接断了"));
  initial.today = {};
  assert.equal(wordsOf(panel(both)), "早上的简报 中午的简报 连接断了");
  assert.ok(!panel(both).includes("aria-busy"));
});

test("主对话里简报的那一条：今天的能打开，手上存着的那一份是出以前、前一天读的也一样；以前某一天的（没有给是哪一份）只有文字", () => {
  const card = (edition: string | null) =>
    render(createElement(OutreachCard, { outreach: outreachOf("briefing-2026-12-23-morning", { kind: "briefing", kind_label: "早晚的简报", target: targetOf("briefing", { briefing_edition: edition }) }), text: "早上的简报" }));
  assert.match(card("morning"), /href="\/outreach\?briefing=morning"[^>]*>打开</);
  assert.ok(!card(null).includes("打开"));
  for (const held of [briefingOf({ outreach_id: null, state_note: "07:00 出" }), briefingOf({ date: "2026-12-22", outreach_id: "briefing-2026-12-22-morning" })]) {
    initial.today = { morning: held };
    assert.ok(card("morning").includes("打开"));
    assert.ok(!card(null).includes("打开"));
  }
});
