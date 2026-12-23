// 要办的表单里填的东西 ↔ 接口：新建交全部，改只交改了的几项（契约 TodoPatch）。
// 只有日期的期限是家里的时区里的那一天，照样显示、照样交回，不按这台设备的时区换算；有钟点的按这台设备的时区填（和日程一样）。
import type { Todo, TodoDue, TodoInput, TodoPatch } from "@/api/generated/model";
import { dayKeyOf, timedISO, timeOf, type DayKey } from "@/lib/calendarDays";

export interface TodoDraft {
  title: string;
  notes: string;
  dated: boolean; // 有没有期限
  day: DayKey | ""; // 还没填过是空的
  timed: boolean; // 到几点为止
  time: string;
  rule: string | null; // 重复规则；没有期限的不能重复
}

export const emptyDraft: TodoDraft = { title: "", notes: "", dated: false, day: "", timed: false, time: "", rule: null };

export function draftOfTodo(todo: Todo): TodoDraft {
  const { date, at } = todo.due ?? {};
  const due = date ? { dated: true, day: date } : at ? { dated: true, day: dayKeyOf(new Date(at)), timed: true, time: timeOf(at) } : {};
  return { ...emptyDraft, title: todo.title, notes: todo.notes, rule: todo.rrule, ...due };
}

// 办完了的只能改标题和备注：填着的时候在别处打了勾，别的几项照旧，不交（交了服务端也不收）
export const allowedDraft = (original: TodoDraft, draft: TodoDraft, done: boolean): TodoDraft =>
  done ? { ...original, title: draft.title, notes: draft.notes } : draft;

// 选了到几点、还没填
export const missesTime = (draft: TodoDraft) => draft.dated && draft.timed && !draft.time;

const dueOf = (draft: TodoDraft): TodoDue => (draft.timed ? { at: timedISO(draft.day, draft.time) } : { date: draft.day });

const ruleOf = (draft: TodoDraft) => (draft.dated ? draft.rule : null);

function sameDue(a: TodoDraft, b: TodoDraft): boolean {
  if (!a.dated || !b.dated) return a.dated === b.dated;
  return a.day === b.day && a.timed === b.timed && (!a.timed || a.time === b.time);
}

export function todoInputOf(draft: TodoDraft): TodoInput {
  return { title: draft.title.trim(), notes: draft.notes.trim(), due: draft.dated ? dueOf(draft) : null, rrule: ruleOf(draft) };
}

// 重复的改了期限、规则没动：只挪这一次，还是以后都改，要问主人（交上去的写法不一样）
export type DueScope = "once" | "onwards";

export const asksDueScope = (original: TodoDraft, draft: TodoDraft): boolean =>
  original.rule !== null && ruleOf(draft) === original.rule && !sameDue(original, draft);

// todoPatchOf 是要交的那几项；什么都没改是 null。original 是打开表单时的样子
export function todoPatchOf(original: TodoDraft, draft: TodoDraft, scope: DueScope = "once"): TodoPatch | null {
  const patch: TodoPatch = {};
  if (draft.title !== original.title) patch.title = draft.title.trim();
  if (draft.notes !== original.notes) patch.notes = draft.notes.trim();
  if (!sameDue(original, draft)) {
    if (draft.dated) patch.due = dueOf(draft);
    else patch.clear_due = true;
  }
  const rule = ruleOf(draft);
  if (rule !== original.rule) patch.rrule = rule ?? "";
  else if (rule !== null && scope === "onwards" && asksDueScope(original, draft)) patch.rrule = rule; // 规则照原样填回去 = 以后都从新的期限数
  return Object.keys(patch).length ? patch : null;
}
