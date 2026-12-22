import assert from "node:assert/strict";
import { after, test } from "node:test";

import { openBrowser } from "../../testing/browser.ts";

const browser = await openBrowser();
const { allDayAlertAt, defaultAlerts } = await import("./alerts.ts");
after(() => browser.close());

const defaults = { timed_alerts: [3600], all_day_alerts: [14400], short_notice_seconds: 3600, short_notice_alerts: [0] };
const now = new Date(2026, 11, 23, 12, 0).getTime(); // 这台设备的 12 月 23 日 12:00
const event = (startDay: string, startTime: string, more = {}) => ({ allDay: false, startDay, startTime, rule: null, ...more });

test("没选提醒：有钟点的、马上开始的、全天的各用服务端给的那一套", () => {
  assert.deepEqual(defaultAlerts(defaults, event("2026-12-23", "15:00"), now), [3600]);
  assert.deepEqual(defaultAlerts(defaults, event("2026-12-23", "12:30"), now), [0]);
  assert.deepEqual(defaultAlerts(defaults, event("2026-12-24", "", { allDay: true }), now), [14400]);
});

test("响的时间过了的不填；重复的看以后的每一次，照填", () => {
  assert.deepEqual(defaultAlerts(defaults, event("2026-12-23", "11:00"), now), []);
  assert.deepEqual(defaultAlerts(defaults, event("2026-12-23", "", { allDay: true }), now), []);
  assert.deepEqual(defaultAlerts(defaults, event("2026-12-23", "11:00", { rule: "FREQ=DAILY" }), now), [3600]);
});

test("服务端没给默认的（还没读到、没开日历）、时刻还没填：不填", () => {
  assert.deepEqual(defaultAlerts(null, event("2026-12-24", "15:00"), now), []);
  assert.deepEqual(defaultAlerts(undefined, event("2026-12-24", "15:00"), now), []);
  assert.deepEqual(defaultAlerts(defaults, event("2026-12-24", ""), now), []);
});

test("全天的提醒写成哪天几点", () => {
  assert.deepEqual(allDayAlertAt(14400), { days: 1, time: "20:00" });
  assert.deepEqual(allDayAlertAt(0), { days: 0, time: "00:00" });
  assert.deepEqual(allDayAlertAt(86400), { days: 1, time: "00:00" });
  assert.deepEqual(allDayAlertAt(86400 + 3600), { days: 2, time: "23:00" });
});
