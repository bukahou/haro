import assert from "node:assert/strict";
import { test } from "node:test";

import type { Note, NoteList } from "@/api/generated/model";

import { afterReload, carryOf, noteUpdateOf, withOlder } from "./notes.ts";

const noteOf = (id: number, more: Partial<Note> = {}): Note => ({
  note_id: id, content: `第 ${id} 条`, resident: false, essential: false, created_at: "2026-12-01T00:00:00Z", updated_at: "2026-12-01T00:00:00Z", forgotten_at: null, ...more,
});
const listOf = (ids: number[], next: number | null, forgotten: number[] = []): NoteList => ({
  notes: ids.map((id) => noteOf(id)), next_before: next, total: 9, forgotten: forgotten.map((id) => noteOf(id)), resident_usage: { used_chars: 0, max_chars: 1500, left_out: [], note: null },
});
const ids = (list: NoteList) => [list.notes.map((note) => note.note_id), list.next_before];

test("改一条：只交改了的；什么都没改不交", () => {
  const note = noteOf(1, { content: "爱吃牛肉", resident: true });
  assert.equal(noteUpdateOf(note, { content: " 爱吃牛肉 ", carry: "resident" }), null);
  assert.deepEqual(noteUpdateOf(note, { content: "不吃牛肉", carry: "resident" }), { content: "不吃牛肉" });
  assert.deepEqual(noteUpdateOf(note, { content: "爱吃牛肉", carry: "always" }), { essential: true });
  assert.deepEqual(noteUpdateOf({ ...note, essential: true }, { content: "爱吃牛肉", carry: "resident" }), { essential: false, resident: true });
  assert.deepEqual(noteUpdateOf(note, { content: "不吃牛肉", carry: "onDemand" }), { content: "不吃牛肉", resident: false });
  assert.equal(carryOf({ resident: true } as Note), "resident"); // 服务端没给 essential
});

test("改完重新读第一页：往前翻出来的留着，忘掉的不留；没有更早的就只有这一页", () => {
  const held = withOlder(listOf([9, 8], 8), listOf([8, 7, 6], 6));
  assert.deepEqual(ids(held), [[9, 8, 7, 6], 6]);
  assert.deepEqual(ids(afterReload(held, listOf([10, 9], 9, [7]))), [[10, 9, 8, 6], 6]);
  assert.deepEqual(ids(afterReload(held, listOf([9], null))), [[9], null]);
  assert.deepEqual(ids(afterReload(null, listOf([9, 8], 8))), [[9, 8], 8]);
});
