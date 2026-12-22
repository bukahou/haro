// 跑法：npm test（Node 自带的测试，不用另装东西）
import assert from "node:assert/strict";
import { test } from "node:test";

import type { Occurrence } from "@/api/generated/model";

import { daysOf, monthCells, truncationNotes } from "./calendarDays.ts";

const allDay = (start: string, end: string) => ({ start: `${start}T00:00:00Z`, end: `${end}T00:00:00Z`, event: { all_day: true } }) as Occurrence;

test("占很多天的日程，翻到后面的月份也看得到，只给看得到的那几天", () => {
  const leave = allDay("2026-10-01", "2027-04-01"); // 10 月 1 日到 3 月 31 日
  const january = daysOf(leave, "2026-12-27", "2027-02-06");
  assert.equal(january.length, 42);
  assert.equal(january[0], "2026-12-27");
  assert.deepEqual(daysOf(leave, "2027-03-28", "2027-05-01"), ["2027-03-28", "2027-03-29", "2027-03-30", "2027-03-31"]);
  assert.deepEqual(daysOf(leave, "2027-04-04", "2027-05-01"), []);
});

test("月视图总是整周，每一天都在、不重复", () => {
  for (let year = 2025; year <= 2030; year++) {
    for (let month = 0; month < 12; month++) {
      const cells = monthCells(year, month);
      assert.equal(cells.length % 7, 0, `${year}-${month + 1} 有 ${cells.length} 格`);
      assert.equal(new Set(cells).size, cells.length);
      const days = new Date(year, month + 1, 0).getDate();
      assert.equal(cells.filter((key) => key.startsWith(`${year}-${String(month + 1).padStart(2, "0")}-`)).length, days);
    }
  }
});

test("没有全列的日程的说明，每条一句；平常没有", () => {
  const plain = allDay("2026-12-01", "2026-12-02");
  const cut = { ...plain, truncation_note: "「喝水」次数太多，只列到 12月19日" };
  assert.deepEqual(truncationNotes([plain, cut, plain]), ["「喝水」次数太多，只列到 12月19日"]);
  assert.deepEqual(truncationNotes([plain]), []);
});
