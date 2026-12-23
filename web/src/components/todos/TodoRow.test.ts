import assert from "node:assert/strict";
import { after, test } from "node:test";

import type { Todo } from "@/api/generated/model";

import { openBrowser } from "../../testing/browser.ts";

const browser = await openBrowser();
const { createElement } = await import("react");
const { render, wordsOf } = await import("../../testing/render.ts");
const { useTodos } = await import("../../stores/todos.ts");
const { useClientConfig } = await import("../../stores/clientConfig.ts");
const { TodoRow } = await import("./TodoRow.tsx");
const { TodoForm } = await import("./TodoForm.tsx");
const { TodosEntry } = await import("./TodosEntry.tsx");
const { draftOfTodo, emptyDraft } = await import("./draft.ts");
after(() => browser.close());

const base: Todo = {
  todo_id: 7, title: "交电费", notes: "便利店就能交", due: { date: "2026-12-20" }, due_label: "过期 3 天", due_date_label: "12月20日", rrule: "FREQ=MONTHLY", repeat_label: "每月 20 日",
  standing: "overdue", done_at: null, done_label: null, can_toggle: true, toggle_note: null, created_at: "", updated_at: "",
};
const html = (todo: Partial<Todo>) => render(createElement(TodoRow, { todo: { ...base, ...todo } }));
const button = (markup: string) => /<button[^>]*>/.exec(markup)?.[0] ?? "";

test("没办的一件：期限、重复照接口给的字写，过期的旁边写是哪天；点标题去那一件", () => {
  const markup = html({});
  assert.equal(wordsOf(markup), "交电费 过期 3 天 12月20日 每月 20 日 便利店就能交");
  assert.match(markup, /href="\/todos\/7"/);
  assert.match(button(markup), /aria-checked="false"/);
  assert.doesNotMatch(wordsOf(html({ standing: "today", due_label: "今天 15:00" })), /12月20日/);
});

test("办完的：写什么时候办完的；勾点不了的写原因、不能点", () => {
  const done: Partial<Todo> = { standing: "done", done_at: "2026-12-23T03:00:00Z", done_label: "12月23日 12:00 办完", due_label: null };
  assert.match(wordsOf(html(done)), /12月23日 12:00 办完/);
  assert.match(button(html(done)), /aria-checked="true"/);
  assert.doesNotMatch(button(html(done)), /disabled/);
  const locked = html({ ...done, can_toggle: false, toggle_note: "下一次已经改过，取消不了" });
  assert.match(button(locked), /disabled/);
  assert.match(wordsOf(locked), /下一次已经改过，取消不了/);
});

test("点了以后、服务端还没答时已经画上；没收到回答的说明写在那一件下面，服务端给的原因不写在这里（在提示里）", (context) => {
  const initial = useTodos.getInitialState();
  context.after(() => Object.assign(initial, { acting: {}, troubles: {} }));
  // 渲染成 HTML 时读的是 store 最初的样子
  Object.assign(initial, { acting: { 7: "complete" } });
  assert.match(button(html({})), /aria-checked="true"/);
  Object.assign(initial, { acting: {}, troubles: { 7: { step: "complete", trouble: { kind: "unsure" } } } });
  assert.match(wordsOf(html({})), /不知道做成没有。 看看现在怎样/);
  Object.assign(initial, { troubles: { 7: { step: "complete", trouble: { kind: "problem", message: "已经办完了" } } } });
  assert.doesNotMatch(wordsOf(html({})), /已经办完了/);
});

test("没见过的 standing、少了的字段都照样显示", () => {
  assert.match(wordsOf(html({ standing: "以后加的", due_label: "说不准" })), /交电费 说不准/);
  assert.equal(wordsOf(html({ notes: undefined, due: undefined, due_label: undefined, due_date_label: undefined, repeat_label: undefined, toggle_note: undefined } as never)), "交电费");
});

const form = (todo: Partial<Todo> | null, problems = {}) => {
  const editing = todo ? { ...base, ...todo } : undefined;
  return render(createElement(TodoForm, { initial: editing ? draftOfTodo(editing) : emptyDraft, todo: editing, today: "2026-12-23", busy: false, problems, onSave: () => undefined, onCancel: () => undefined }));
};

test("表单：没有期限时不问重复；语音里定的规则按接口给的说法留着；办完了的只能改标题和备注", () => {
  assert.doesNotMatch(wordsOf(form(null)), /重复|到几点/);
  const weekly = form({ rrule: "FREQ=WEEKLY;BYDAY=WE", repeat_label: "每周三" });
  assert.match(wordsOf(weekly), /不变：每周三/);
  assert.match(weekly, /value="2026-12-20"/);
  const done = form({ done_at: "2026-12-23T03:00:00Z" });
  assert.doesNotMatch(wordsOf(done), /期限|重复/);
  assert.match(wordsOf(done), /要办什么.*备注/);
});

test("表单：服务端指出哪一项不对，说明在那一项下面；字数上限没读到时不限", (context) => {
  const problems = { "/title": "标题不能是空的", "/due": "期限不对", "/rrule": "和规则对不上", "/notes": "备注太长" };
  for (const detail of Object.values(problems)) assert.ok(wordsOf(form({}, problems)).includes(detail), detail);
  assert.ok(wordsOf(form({}, { "/due/date": "日期不对" })).includes("日期不对"));
  assert.doesNotMatch(form({}), /maxLength/i);
  const initial = useClientConfig.getInitialState();
  context.after(() => Object.assign(initial, { config: null }));
  Object.assign(initial, { config: { limits: { todo_title_max_chars: 200, todo_notes_max_chars: 2000 }, todos: { time_zone: "Pacific/Kiritimati", nag_times: [], nag_note: null } } });
  assert.match(form({}), /maxLength="200"/i);
  assert.doesNotMatch(wordsOf(form({})), /Kiritimati/); // 只有日期的和时区无关
  assert.match(wordsOf(form({ due: { at: "2026-12-20T03:00:00Z" } })), /家里的时间（Pacific\/Kiritimati）/);
});

test("「要办的」入口：没有的那一项不写", () => {
  const words = (open: number, today: number, overdue: number) => wordsOf(render(createElement(TodosEntry, { counts: { open, today, overdue } })));
  assert.equal(words(5, 2, 1), "要办的 今天 2 件，过期 1 件，没办的一共 5 件");
  assert.equal(words(3, 0, 0), "要办的 没办的一共 3 件");
  assert.equal(words(0, 0, 0), "要办的 现在没有");
});
