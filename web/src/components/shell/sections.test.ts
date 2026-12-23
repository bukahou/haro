import assert from "node:assert/strict";
import { after, beforeEach, test } from "node:test";

import type { ClientConfig, Overview } from "@/api/generated/model";

import { openBrowser } from "../../testing/browser.ts";
import { until } from "../../testing/until.ts";

const browser = await openBrowser();
const { useSession } = await import("../../auth/session.ts");
const { overdueErasures, useAccount, waitingCount } = await import("../../stores/account.ts");
const { sectionsOf } = await import("./sections.ts");
after(() => browser.close());
beforeEach(() => useSession.getState().signIn({ accessToken: "a", refreshToken: "r" }));

// 一张小票、一个新终端、一个新账号、一条要确认的，另外有两个账号没彻底删成
const busy = { pending: { total: 4, partial: false }, expenses: { pending_receipts: 1 }, admin: { pending_accounts: 1, pending_terminals: 1, overdue_erasures: 2 } } as Overview;
const config = { todos: { time_zone: "Asia/Tokyo", nag_times: [], nag_note: null } } as unknown as ClientConfig;
const drawn = (overview: Overview | null, settings: ClientConfig | null = config, pathname = "/chat") =>
  sectionsOf(overview, settings, pathname).map((section) => (section.badge ? `${section.key} ${section.badge}` : section.key));

test("同一件事只在一处数：等着处理的都在「等你处理」，没彻底删成的账号在「我的」", () => {
  assert.deepEqual(drawn(busy), ["calendar", "todos", "expenses", "me 2", "pending 4"]);
  assert.deepEqual([waitingCount(busy), overdueErasures(busy)], [4, 2]);
});

test("没有等着处理的时候不占一栏；正开着那一页、有一类数不出来时还在", () => {
  const idle = { ...busy, pending: { total: 0, partial: false }, admin: null } as unknown as Overview;
  assert.deepEqual(drawn(idle), ["calendar", "todos", "expenses", "me"]);
  assert.deepEqual(drawn(idle, config, "/pending").at(-1), "pending");
  assert.deepEqual(drawn({ ...idle, pending: { total: 0, partial: true } }).at(-1), "pending");
});

test("haro 找过你、还没看的才有「找你的」：没看过的在红点上，没确认的另外数；都看过了就不占一栏", () => {
  const found = (unseen: number, unconfirmed: number, pathname?: string) =>
    sectionsOf({ ...busy, outreach: { unseen, unconfirmed } } as Overview, config, pathname ?? "/chat").filter((section) => section.key === "outreach").map(({ badge, unconfirmed: open }) => [badge, open]);
  assert.deepEqual([found(3, 1), found(0, 1), found(0, 0), found(0, 0, "/outreach")], [[[3, 1]], [[0, 1]], [], [[0, 0]]]);
  assert.equal(sectionsOf({ ...busy, outreach: { unseen: 1, unconfirmed: 0 } } as Overview, config, "/chat").at(-2)?.key, "pending"); // 挨着「等你处理」
});

test("服务端没开要办的就没有这一栏；还没读到时先留着；旧的服务端没有的几项当成没有", () => {
  assert.ok(!drawn(busy, { todos: null } as unknown as ClientConfig).includes("todos"));
  assert.deepEqual(drawn(null, null), ["calendar", "todos", "expenses", "me"]);
  assert.deepEqual(drawn({} as Overview, {} as ClientConfig), ["calendar", "expenses", "me"]);
});

test("概览：先发的后到，不会把红点变回处理之前的数", async () => {
  const late: (() => void)[] = [];
  browser.serve((_request, _body, response) => {
    const answer = (total: number) => void response.writeHead(200, { "Content-Type": "application/json" }).end(JSON.stringify({ pending: { total } }));
    if (late.length) return answer(0);
    late.push(() => answer(1));
  });
  const first = useAccount.getState().refresh();
  await until("第一次问到了服务端", () => late.length === 1);
  await useAccount.getState().refresh();
  late[0]();
  await first;
  assert.equal(waitingCount(useAccount.getState().overview), 0);
});
