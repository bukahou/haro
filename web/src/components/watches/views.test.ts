import assert from "node:assert/strict";
import { after, test } from "node:test";

import type { Watch, WatchCheck, WatchKindOption, WatchOptions } from "@/api/generated/model";

import { openBrowser } from "../../testing/browser.ts";

const browser = await openBrowser();
const { createElement } = await import("react");
const { render, wordsOf } = await import("../../testing/render.ts");
const { WatchRow } = await import("./WatchRow.tsx");
const { CheckRow } = await import("./CheckRow.tsx");
const { WatchForm } = await import("./WatchForm.tsx");
const { Looking } = await import("./Looking.tsx");
const { emptyWatch } = await import("./draft.ts");
after(() => browser.close());

const watch: Watch = {
  watch_id: 7, kind: "page", what: "耳机的价格", url: "https://shop.example.com/x", site: "shop.example.com", topic: null, weather: null, mail: null, target_label: "shop.example.com", state: "watching", state_label: "在盯",
  state_note: null, fix_screen: null, value: "11,800円", value_at: "2026-12-24T00:00:00Z", change_label: "从「12,800円」变成「11,800円」", changed_at: "2026-12-24T00:00:00Z", every_hours: 24, every_label: "每天",
  until: "2027-01-23T00:00:00Z", until_label: "盯到1月23日", once: false, tell_now: false, tell_label: "有变化家里响一声", next_check_at: null, last_problem: null, can_pause: true, can_resume: false, can_let_go: false, created_at: "2026-12-24T00:00:00Z", updated_at: "2026-12-24T00:00:00Z",
};
const row = (more: Partial<Watch>) => wordsOf(render(createElement(WatchRow, { watch: { ...watch, ...more } })));

test("清单里的一件：现在的值、从什么变成什么、多久看一次；停了的写状态和原因；没见过的种类、状态照样显示", () => {
  assert.equal(row({}), "耳机的价格 11,800円 从「12,800円」变成「11,800円」 shop.example.com 每天 · 盯到1月23日");
  assert.match(row({ state: "blocked", state_label: "停了，要弄一下", state_note: "授权过期了", can_pause: false }), /耳机的价格 停了，要弄一下 11,800円 .*授权过期了/);
  assert.match(row({ last_problem: "这个网站连不上" }), /这个网站连不上/);
  assert.match(row({ kind: "以后加的", state: "以后加的", state_label: "歇一会儿", value: null }), /耳机的价格 歇一会儿 还没有/);
  assert.equal(row({ kind: "mail", value: "房东：退租", change_label: "有新的：「房东：退租」", target_label: "谷歌邮箱" }), "耳机的价格 房东：退租 谷歌邮箱 每天 · 盯到1月23日"); // 来信的变化就是现在的值，不写两遍
});

test("看过的一次：变了的标出来、写依据、能去原网页；没看成的写原因；不是网址的不给点", () => {
  const check: WatchCheck = { check_id: 1, at: "2026-12-24T00:00:00Z", value: "11,800円", changed: true, change_label: "从「12,800円」变成「11,800円」", note: "降了一千", evidence: "价格 11,800円", url: "https://shop.example.com/x", problem: null };
  const shown = (more: Partial<WatchCheck>, kind = "page") => render(createElement(CheckRow, { check: { ...check, ...more }, kind }));
  assert.match(wordsOf(shown({})), /11,800円 变了 从「12,800円」变成「11,800円」 降了一千 价格 11,800円 去原网页$/);
  assert.match(wordsOf(shown({ value: "房东：退租", evidence: "26 号行吗" }, "mail")), /房东：退租 新的 降了一千 26 号行吗 在谷歌邮箱里打开$/);
  assert.match(wordsOf(shown({ value: null, changed: false, change_label: null, note: null, evidence: null, url: null, problem: "网站说没有这一页了" })), /没看成：网站说没有这一页了$/);
  assert.ok(!shown({ url: "javascript:alert(1)" }).includes("<a "));
});

const kinds: WatchKindOption[] = [
  { kind: "page", label: "网页", min_every_hours: 1, default_every_hours: 24, available: true, note: null, fix_screen: null },
  { kind: "topic", label: "话题", min_every_hours: 6, default_every_hours: 24, available: true, note: null, fix_screen: null },
  { kind: "mail", label: "邮箱来信", min_every_hours: 1, default_every_hours: 3, available: false, note: "还没接谷歌邮箱", fix_screen: "connectors" },
  { kind: "以后加的", label: "股价", min_every_hours: 1, default_every_hours: 1, available: true, note: null, fix_screen: null },
];
const options: WatchOptions = { kinds, every: [1, 3, 6, 24].map((hours) => ({ every_hours: hours, label: `${hours} 小时` })), default_every_hours: 24, days: [{ days: 7, label: "7 天" }, { days: 30, label: "30 天" }], default_days: 30 };
const form = (kind: string, more: object = {}) =>
  render(createElement(WatchForm, { initial: emptyWatch(kind, "2026-12-24", "2027-01-23"), options, busy: false, problems: {}, message: null, onSave: () => undefined, onCancel: () => undefined, ...more }));

test("新建：能盯哪几种照服务端给的列，不会填的那种不列；盯不了的写明原因、给去弄好的那一页，不给交", () => {
  const page = form("page");
  assert.ok(["网页", "话题", "邮箱来信", "网页的地址", "开始盯"].every((part) => wordsOf(page).includes(part)) && !page.includes("股价"));
  assert.match(page, /<option value="24" selected="">24 小时/);
  const closed = form("mail");
  assert.match(wordsOf(closed), /还没接谷歌邮箱 去连接器/);
  assert.ok(closed.includes('href="/me/connectors"') && !closed.includes('type="submit"') && !wordsOf(closed).includes("发件人"));
  assert.ok(!form("topic").includes('<option value="3"')); // 话题最密 6 小时
});

test("等到了以后停不停：新建的先由 haro 按他的话判断；改的写现在是哪样；每天都要符合的天气写明看到那几天过完", () => {
  assert.match(form("page"), /<option value="" selected="">haro 按你说的判断<\/option><option value="true">告诉我一次就停<\/option><option value="false">一直盯到期/);
  const once = form("page", { watch: { ...watch, once: true }, initial: { ...emptyWatch("page", "2026-12-24", "2026-12-24"), once: true } });
  assert.ok(once.includes('<option value="true" selected="">') && !once.includes("haro 按你说的判断"));
  const blank = emptyWatch("weather", "2026-12-24", "2026-12-25");
  const sky = (more: object) => wordsOf(form("weather", { options: { ...options, kinds: [{ ...kinds[0], kind: "weather", label: "天气" }] }, initial: { ...blank, once: true, weather: { ...blank.weather, ...more } } }));
  assert.ok(sky({ everyDay: true }).includes("也看到那几天过完") && !sky({ everyDay: false }).includes("也看到那几天过完"));
});

test("没成的：哪一项不对写在那一项下面，不再另写一遍；整体的、没地方标的写在最上面", () => {
  const refused = wordsOf(form("page", { problems: { "/page/url": "网站不让我看" }, message: "请求的内容不对：page/url：网站不让我看" }));
  assert.equal(refused.split("网站不让我看").length - 1, 1);
  assert.match(wordsOf(form("page", { problems: { "/以后加的": "这样不行" } })), /^这样不行/);
  assert.match(wordsOf(form("page", { message: "最多同时盯 20 件" })), /^最多同时盯 20 件/);
});

test("改的时候：种类不能换；现在的间隔不在可选项里的照样写着；盯多久默认不变", () => {
  const shown = form("page", { watch: { ...watch, every_hours: 8, every_label: "每 8 小时" } });
  assert.ok(!shown.includes('type="radio"') && /<option value="8" selected="">每 8 小时/.test(shown) && /<option value="" selected="">不变/.test(shown));
  assert.match(wordsOf(form("mail", { watch: { ...watch, kind: "mail" } })), /还没接谷歌邮箱 去连接器 .*发件人.*保存/); // 要先弄好的，别的几项照样能改
});

test("等的时候写明在做什么：网站的名字、搜什么；在查做成了没有的时候不能再点取消", () => {
  const waiting = (draft: object, settling: "cancelled" | "lost" | null = null) =>
    render(createElement(Looking, { attempt: { draft: { ...emptyWatch("page", "2026-12-24", "2026-12-24"), ...draft }, waiting: true, looking: true, settling, startedAt: Date.now(), problems: {}, message: null }, onCancel: () => undefined }));
  assert.match(wordsOf(waiting({ url: "shop.example.com/a?b=1" })), /^正在打开 shop\.example\.com，找你要盯的 .*等了 0 秒 取消$/);
  assert.match(wordsOf(waiting({ kind: "topic", search: "iPhone 18" })), /^正在网上搜「iPhone 18」/);
  assert.match(wordsOf(waiting({ kind: "weather" })), /^正在查家里那几天的预报/);
  assert.match(waiting({}, "lost"), /正在看盯上了没有[\s\S]*<button[^>]*disabled/);
});
