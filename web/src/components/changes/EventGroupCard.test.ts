import assert from "node:assert/strict";
import { after, beforeEach, test } from "node:test";

import type { Change, EventGroup } from "@/api/generated/model";
import type { LiveBlock } from "@/stores/liveTurn";

import { openBrowser } from "../../testing/browser.ts";

const browser = await openBrowser();
const { createElement } = await import("react");
const { render, wordsOf } = await import("../../testing/render.ts");
const { EventGroupCard } = await import("./EventGroupCard.tsx");
const { TurnView } = await import("../chat/TurnView.tsx");
const { useChanges } = await import("../../stores/changes.ts");
const { applyEvent } = await import("../../stores/liveTurn.ts");
after(() => browser.close());
const initial = useChanges.getInitialState(); // 渲染成 HTML 时 zustand 交出的是最初的状态：直接改它
beforeEach(() => void (initial.known = {}));

const change = (id: string, more: Partial<Change> = {}): Change => ({
  change_id: id, kind: "event", action: "created", title: "记了一条日程", at: "2026-12-24T00:00:00Z", state: "current", state_note: null, fields: [], conflicts: [], conflicts_note: null,
  item: { label: `日程${id}`, detail: "1月10日 09:00", alerts: "提前 10 分钟", occurrence: { event: { event_id: `ev${id}` }, start: "2027-01-10T00:00:00Z", end: "2027-01-10T01:00:00Z", recurring: false } },
  undo: { available: true, redo_available: false, until: null, until_note: "1月23日前能撤销", reason: null }, ...more,
} as unknown as Change);
const undone = (id: string) => change(id, { state: "undone", state_note: "撤销了", undo: { available: false, redo_available: true, until: null, until_note: null, reason: null } });
const group = (items: Change[], note: string | null = null): EventGroup => ({ group_id: "1", title: `记了 ${items.length} 条日程`, note, items });
const card = (of: EventGroup) => render(createElement(EventGroupCard, { group: of }));

test("一张卡片列出每一条，每条自己的「不要这条」；期限一样的只写一遍；和别的撞了的写在那一条下面", () => {
  const page = card(group([change("1"), change("2", { conflicts: [{ event_id: "x", start: "s", text: "10:00 牙医" }], conflicts_note: "和这些撞了" } as Partial<Change>), change("3")]));
  assert.match(wordsOf(page), /^记了 3 条日程 日程1 1月10日 09:00 .*日程2 .*不要这条 和这些撞了 10:00 牙医 日程3 .*1月23日前能撤销$/);
  for (const id of ["1", "2", "3"]) assert.ok(page.includes(`aria-label="不要这条：日程${id}"`) && page.includes(`/calendar/event/ev${id}`));
  assert.equal(page.split("1月23日前能撤销").length, 2);
});

test("去掉了的还列着、能找回，点不进去；写着去掉了几条；刚在这里、别处去掉的马上跟着变，那一句说的还是之前的就先不写", () => {
  const page = card(group([change("1"), undone("2")], "去掉了 1 条"));
  assert.match(wordsOf(page), /去掉了 1 条 .*日程2 .*撤销了 找回/);
  assert.ok(!page.includes("/calendar/event/ev2"));
  initial.known = { "1": { change: undone("1"), read: 1 } };
  const now = wordsOf(card(group([change("1"), undone("2")], "去掉了 1 条")));
  assert.ok(!now.includes("去掉了 1 条") && !now.includes("不要这条"), now);
});

test("收流：第二条起换成一张，放在第一条的位置；后来的换掉前面的；同一条再来一次不重复；别的卡片不动", () => {
  const other: LiveBlock = { type: "change", change: change("9") };
  let blocks: LiveBlock[] = [other];
  blocks = applyEvent(blocks, { type: "change", change: change("1") });
  blocks = applyEvent(blocks, { type: "text", text: "还有一条" });
  blocks = applyEvent(blocks, { type: "event_group", event_group: group([change("1"), change("2")]) });
  assert.deepEqual(blocks.map((block) => block.type), ["change", "event_group", "text"]);
  blocks = applyEvent(blocks, { type: "event_group", event_group: group([change("1"), change("2"), change("3")]) });
  assert.deepEqual(blocks.map((block) => (block.type === "event_group" ? block.event_group.items.length : block.type)), ["change", 3, "text"]);
  assert.equal(applyEvent(blocks, { type: "change", change: change("2") }), blocks);
  blocks = applyEvent(blocks, { type: "event_group", event_group: { ...group([change("5"), change("6")]), group_id: "5" } }); // 又起了一张
  assert.deepEqual(blocks.map((block) => block.type), ["change", "event_group", "text", "event_group"]);
  assert.equal(applyEvent(blocks, { type: "event_group" }), blocks);
});

test("重新打开对话：记录里也是一张", () => {
  const turn = { seq: 1, at: null, said: "都记下来", reply: [{ type: "event_group" as const, event_group: group([change("1"), change("2")]) }, { type: "text" as const, text: "第三条的日期看不清，是几号？" }] };
  const page = wordsOf(render(createElement(TurnView, { turn, conversationId: "voice", busy: false, explained: false, live: null, revisable: true })));
  assert.match(page, /都记下来 记了 2 条日程 .*第三条的日期看不清/);
});
