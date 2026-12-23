import assert from "node:assert/strict";
import { after, test } from "node:test";

import type { OutreachSettings } from "@/api/generated/model";

import { briefingSettingOf } from "../../testing/briefing.ts";
import { openBrowser } from "../../testing/browser.ts";

const browser = await openBrowser();
const { createElement } = await import("react");
const { render, wordsOf } = await import("../../testing/render.ts");
const { useOutreachSettings } = await import("../../stores/outreachSettings.ts");
const { OutreachSettingsSection } = await import("./OutreachSettingsSection.tsx");
after(() => browser.close());

const settings: OutreachSettings = {
  quiet_hours: { enabled: false, start: "23:00", end: "07:00", time_zone: "Asia/Tokyo", label: "没有安静时段", note: "安静时段里家里不出声", is_default: false },
  quiet_until: null, quiet_until_label: null, quiet_until_options: [{ label: "1 小时（到 15:30）", quiet_until: "2026-12-23T06:30:00Z" }, { label: "到早上（07:00）", quiet_until: "2026-12-23T22:00:00Z" }],
  kinds: [], todo_nag_note: null,
  briefings: [briefingSettingOf({ time: "06:30", is_default: false }), briefingSettingOf({ edition: "evening", label: "晚上的简报", note: "明天的安排", enabled: false, time: "21:00", earliest: "15:00", latest: "23:30" })],
};
const html = (more: Partial<OutreachSettings> = {}) => {
  useOutreachSettings.getInitialState().settings = { ...settings, ...more };
  return render(createElement(OutreachSettingsSection));
};
const words = (more?: Partial<OutreachSettings>) => wordsOf(html(more));

test("临时安静放在最上面：没有时给服务端写好的几个可选的；正安静着写到几点、能提前结束，不再给选", () => {
  assert.match(words(), /^怎么找你 先安静一会儿 1 小时（到 15:30） 到早上（07:00） 安静时段 没有安静时段/);
  const quiet = words({ quiet_until: "2026-12-23T14:00:00Z", quiet_until_label: "安静到 23:00，你自己定的提醒照响" });
  assert.match(quiet, /^怎么找你 先安静一会儿 安静到 23:00，你自己定的提醒照响 现在结束 安静时段/);
});

test("早晚的简报：开着的能改几点（能定的范围照服务端给的）、说明；关着的只有开关和说明；没定过的不给「回到默认」", () => {
  assert.match(words(), /早上的简报 几点出（04:00 到 11:30） 今天的安排、要办的 回到默认 晚上的简报 明天的安排$/);
  const page = html();
  assert.match(page, /type="time"[^>]*value="06:30"/);
  assert.ok(!page.includes('value="21:00"'));
  assert.deepEqual([...page.matchAll(/aria-checked="(\w+)" aria-label="([^"]*)"/g)].map(([, on, name]) => `${name} ${on}`), ["安静时段 false", "早上的简报 true", "晚上的简报 false"]);
});

test("以前的服务端没有临时安静、没有简报：和以前一样", () => {
  const old = Object.fromEntries(Object.entries(settings).filter(([key]) => !/quiet_until|briefings/.test(key))) as unknown as OutreachSettings;
  useOutreachSettings.getInitialState().settings = old;
  assert.equal(wordsOf(render(createElement(OutreachSettingsSection))), "怎么找你 安静时段 没有安静时段 安静时段里家里不出声 回到默认");
});
