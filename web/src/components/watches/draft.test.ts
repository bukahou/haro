import assert from "node:assert/strict";
import { test } from "node:test";

import type { Watch, WatchKindOption } from "@/api/generated/model";

await import("../../testing/browser.ts");
const { draftOfWatch, emptyWatch, everyOf, looksAgain, missingOf, problemUnder, unplacedProblems, watchInputOf, watchPatchOf } = await import("./draft.ts");

const blank = (kind: string) => emptyWatch(kind, "2026-12-24", "2027-01-23");
const kindOf = (kind: string, more: Partial<WatchKindOption> = {}): WatchKindOption => ({ kind, label: kind, min_every_hours: 1, default_every_hours: 24, available: true, note: null, fix_screen: null, ...more });
const watchOf = (more: Partial<Watch>) => ({ watch_id: 1, kind: "page", what: "价格", url: "https://a.example.com/", topic: null, weather: null, mail: null, tell_now: false, once: false, every_hours: 24, ...more }) as Watch;

test("新建：只交这一种要的；没动过多久一次、盯多久的不交，用服务端的默认；没写 https:// 的补上，空的几格不交", () => {
  assert.deepEqual(watchInputOf({ ...blank("page"), what: " 价格 ", url: " a.example.com:8080/x " }, kindOf("page")), { what: "价格", page: { url: "https://a.example.com:8080/x" }, tell_now: false });
  assert.deepEqual(watchInputOf({ ...blank("topic"), what: "发售日", search: " iPhone ", everyHours: 3, days: 7 }, kindOf("topic", { min_every_hours: 6 })), { what: "发售日", topic: { search: "iPhone" }, tell_now: false, every_hours: 6, days: 7 }); // 先选了 3 小时再换成话题：最密 6
  assert.deepEqual(watchInputOf({ ...blank("mail"), what: "房东来信", mail: { from: [" a@example.com ", ""], subject: [""], words: [] } }, kindOf("mail")).mail, { from: ["a@example.com"] });
  const weather = { ...blank("weather").weather, everyDay: true, conditions: [{ metric: "low", compare: "below", number: "-5" }] };
  assert.deepEqual(watchInputOf({ ...blank("weather"), what: "冷", weather }, kindOf("weather")).weather, { place: null, from: "2026-12-24", to: "2027-01-23", match: "all", conditions: [{ metric: "low", compare: "below", number: -5 }] });
  assert.equal(watchInputOf({ ...blank("page"), what: "价格", url: "a.example.com", once: true }, kindOf("page")).once, true); // 没选过的不交：由 haro 判断
  assert.deepEqual([everyOf(blank("mail"), kindOf("mail", { default_every_hours: 3 })), everyOf(blank("page"), kindOf("page"))], [3, 24]);
});

test("还没填的先说，不去白等一趟", () => {
  assert.deepEqual([missingOf(blank("page")), missingOf(blank("topic")), missingOf({ ...blank("mail"), what: "x" })], [["/page/url", "/what"], ["/topic/search", "/what"], ["/mail"]]);
  assert.deepEqual(missingOf({ ...blank("weather"), what: "x", weather: { ...blank("weather").weather, conditions: [{ metric: "low", compare: "below", number: "0" }, { metric: "high", compare: "above", number: "" }] } }), ["/weather/conditions/1/number"]); // 0 是填了的
});

test("改：只交改了的几项，换了盯什么的整个交；什么都没改不交", () => {
  const page = draftOfWatch(watchOf({}), "2026-12-24");
  assert.equal(watchPatchOf(page, page), null);
  assert.deepEqual(watchPatchOf(page, { ...page, everyHours: 6, tellNow: true }), { every_hours: 6, tell_now: true });
  assert.deepEqual([watchPatchOf(page, { ...page, once: true }), watchPatchOf({ ...page, once: true }, { ...page, once: false })], [{ once: true }, { once: false }]);
  assert.deepEqual(watchPatchOf(page, { ...page, url: "https://b.example.com/", days: 30 }), { page: { url: "https://b.example.com/" }, days: 30 });
  const sky = draftOfWatch(watchOf({ kind: "weather", what: "不下雨", url: null, weather: { place: "大阪市", from: "2026-12-26", to: "2026-12-27", match: "all", conditions: [{ metric: "rain_chance", compare: "at_most", number: 30 }] } }), "2026-12-24");
  assert.equal(watchPatchOf(sky, sky), null);
  assert.deepEqual(watchPatchOf(sky, { ...sky, weather: { ...sky.weather, to: "2026-12-28" } })?.weather, { place: "大阪市", from: "2026-12-26", to: "2026-12-28", match: "all", conditions: [{ metric: "rain_chance", compare: "at_most", number: 30 }] });
  const mail = draftOfWatch(watchOf({ kind: "mail", url: null, mail: { subject: ["退租"] } }), "2026-12-24");
  assert.deepEqual([mail.mail.from, watchPatchOf(mail, mail)], [[""], null]); // 没写的留一格空的，不算改
});

test("哪几种改动服务端要当场再看：换了盯什么的，天气的名字不算", () => {
  assert.deepEqual([looksAgain("page", { what: "x" }), looksAgain("weather", { what: "x" }), looksAgain("mail", { mail: { from: ["a"] } }), looksAgain("page", { every_hours: 3, days: 7, tell_now: true })], [true, false, true, false]);
});

test("哪一项不对：里面的也算在它上面；表单里没有地方标的另外说", () => {
  const problems = { "/mail/from/1": "太长", "/mail": "还没接", "/以后加的": "不行" };
  assert.deepEqual([problemUnder(problems, "/mail/from"), problemUnder(problems, "/mail", true), problemUnder(problems, "/mailbox"), problemUnder(problems, "/what")], ["太长", "还没接", null, null]);
  assert.deepEqual(unplacedProblems(problems), ["不行"]);
});
