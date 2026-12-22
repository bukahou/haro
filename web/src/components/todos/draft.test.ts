import assert from "node:assert/strict";
import { test } from "node:test";

import type { Todo } from "@/api/generated/model";

process.env.TZ = "America/Los_Angeles"; // 这台设备在别的时区：家里（东京）的日子不能跟着变
await import("../../testing/browser.ts");
const { allowedDraft, asksDueScope, draftOfTodo, emptyDraft, missesTime, todoInputOf, todoPatchOf } = await import("./draft.ts");

const todoOf = (more: Partial<Todo>) => ({ title: "交电费", notes: "", due: null, rrule: null, ...more }) as Todo;
const dated = draftOfTodo(todoOf({ due: { date: "2026-12-24" } }));
const weekly = draftOfTodo(todoOf({ due: { date: "2026-12-23" }, rrule: "FREQ=WEEKLY;BYDAY=WE" }));

test("只有日期的期限：照接口给的那一天填、照样交回，不按这台设备的时区换算", () => {
  assert.deepEqual([dated.day, dated.timed], ["2026-12-24", false]);
  assert.deepEqual(todoInputOf(dated), { title: "交电费", notes: "", due: { date: "2026-12-24" }, rrule: null });
  assert.equal(todoPatchOf(dated, dated), null); // 什么都没改：不交
});

test("有钟点的：按这台设备的时区填，换成时刻交；没动就不交", () => {
  const timed = draftOfTodo(todoOf({ due: { at: "2026-12-24T06:00:30Z" } }));
  assert.deepEqual([timed.day, timed.time], ["2026-12-23", "22:00"]);
  assert.equal(todoPatchOf(timed, timed), null);
  assert.deepEqual(todoPatchOf(timed, { ...timed, time: "23:00" }), { due: { at: "2026-12-24T07:00:00.000Z" } });
  assert.deepEqual([missesTime({ ...timed, time: "" }), missesTime(timed), missesTime({ ...timed, dated: false, time: "" })], [true, false, false]);
});

test("只交改了的几项；清空按契约的写法，不写 null", () => {
  const noted = draftOfTodo(todoOf({ notes: "在柜台交", due: { date: "2026-12-24" } }));
  assert.deepEqual(todoPatchOf(noted, { ...noted, title: " 交水费 " }), { title: "交水费" });
  assert.deepEqual(todoPatchOf(noted, { ...noted, notes: "" }), { notes: "" });
  assert.deepEqual(todoPatchOf(noted, { ...noted, dated: false }), { clear_due: true });
  assert.deepEqual(todoPatchOf(noted, { ...noted, rule: "FREQ=MONTHLY" }), { rrule: "FREQ=MONTHLY" });
  assert.deepEqual(todoPatchOf(weekly, { ...weekly, rule: null }), { rrule: "" });
  assert.deepEqual(todoPatchOf(weekly, { ...weekly, dated: false }), { clear_due: true, rrule: "" }); // 没有期限的不能重复
});

test("重复的只改了期限才问：只这一次只交期限，以后都改连规则一起交回；动了规则的不问", () => {
  const moved = { ...weekly, day: "2026-12-30" };
  assert.equal(asksDueScope(weekly, moved), true);
  assert.deepEqual(todoPatchOf(weekly, moved, "once"), { due: { date: "2026-12-30" } });
  assert.deepEqual(todoPatchOf(weekly, moved, "onwards"), { due: { date: "2026-12-30" }, rrule: "FREQ=WEEKLY;BYDAY=WE" });
  for (const other of [{ ...moved, rule: "FREQ=DAILY" }, { ...weekly, dated: false }, { ...weekly, title: "倒垃圾" }]) assert.equal(asksDueScope(weekly, other), false);
  assert.equal(asksDueScope(dated, { ...dated, day: "2026-12-30" }), false); // 不重复的
  assert.deepEqual(todoPatchOf(weekly, { ...weekly, title: "倒垃圾" }, "onwards"), { title: "倒垃圾" });
});

test("填着的时候在别处打了勾：只交标题和备注，也不再问期限", () => {
  const filled = { ...weekly, title: "倒垃圾", day: "2026-12-30" };
  assert.deepEqual(todoPatchOf(weekly, allowedDraft(weekly, filled, true)), { title: "倒垃圾" });
  assert.equal(asksDueScope(weekly, allowedDraft(weekly, filled, true)), false);
  assert.equal(allowedDraft(weekly, filled, false), filled);
});

test("新建：没有期限的不带重复；以后加的期限写法认不出时当成没有，也不会把它改掉", () => {
  assert.deepEqual(todoInputOf({ ...emptyDraft, title: "买灯泡", day: "2026-12-24", rule: "FREQ=DAILY" }), { title: "买灯泡", notes: "", due: null, rrule: null });
  const strange = draftOfTodo(todoOf({ due: { month: "2026-12" } as never }));
  assert.equal(strange.dated, false);
  assert.deepEqual(todoPatchOf(strange, { ...strange, title: "别的" }), { title: "别的" });
});
