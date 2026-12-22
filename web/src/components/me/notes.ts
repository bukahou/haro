// 长期记忆那一页的两件事：改一条时只交改了的几项；一页一页翻出来的几条，重新读第一页以后怎么接上。
import type { Note, NoteList, NoteUpdate } from "@/api/generated/model";

// 一条记忆什么时候带给 haro：永远带着、每次带着（位置够的话）、用到再找
export const carries = ["always", "resident", "onDemand"] as const;
export type Carry = (typeof carries)[number];

export const carryOf = (note: Pick<Note, "essential" | "resident">): Carry => (note.essential ? "always" : note.resident ? "resident" : "onDemand");

// 契约 NoteUpdate 的写法：essential = true 连带 resident，resident = false 连带 essential = false
const carryUpdates: Record<Carry, NoteUpdate> = {
  always: { essential: true },
  resident: { essential: false, resident: true },
  onDemand: { resident: false },
};

export interface NoteDraft {
  content: string;
  carry: Carry;
}

// noteUpdateOf 是要交的那几项；什么都没改是 null。
export function noteUpdateOf(note: Note, draft: NoteDraft): NoteUpdate | null {
  const content = draft.content.trim();
  const update: NoteUpdate = {
    ...(content === note.content ? {} : { content }),
    ...(draft.carry === carryOf(note) ? {} : carryUpdates[draft.carry]),
  };
  return Object.keys(update).length ? update : null;
}

// afterReload 把重新读到的第一页接上手上往前翻出来的几条（编号大的新）；忘掉了的不留。
export function afterReload(held: NoteList | null, first: NoteList): NoteList {
  const oldest = first.notes.at(-1)?.note_id;
  if (!held || first.next_before === null || oldest === undefined) return first;
  const forgotten = new Set(first.forgotten.map((note) => note.note_id));
  const older = held.notes.filter((note) => note.note_id < oldest && !forgotten.has(note.note_id));
  return older.length ? { ...first, notes: [...first.notes, ...older], next_before: held.next_before } : first;
}

// withOlder 接上往前翻的一页；重复的不要。
export function withOlder(held: NoteList, page: NoteList): NoteList {
  const known = new Set(held.notes.map((note) => note.note_id));
  return { ...held, notes: [...held.notes, ...page.notes.filter((note) => !known.has(note.note_id))], next_before: page.next_before };
}
