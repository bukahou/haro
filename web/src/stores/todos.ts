"use client";

// 要办的：没办的（服务端分好组，一次给全）和办完的（往前翻）。分组、先后、期限怎么说都是服务端给的；这里管打勾：马上有反应、
// 连点只做一次、没收到回答时查一查做成没有，和什么时候重新读。
//
// 打了勾的先留在原来的位置（画上线），停手一会儿才重新读列表：一件件勾下去时，下面的不会忽然往上挪、点错。重复的下一次也到那时才出来，
// 放在哪一组由服务端定。
import { create } from "zustand";

import type { Todo, TodoCompletion, TodoGroup, TodoPage } from "@/api/generated/model";
import { completeTodo, getTodo, listTodos, reopenTodo } from "@/api/generated/todos/todos";
import { problemMessage, problemOf } from "@/api/problem";
import { without } from "@/lib/without";

import { useChanges, type StepTrouble } from "./changes";

export type TodoView = "open" | "done";
export type TodoStep = "complete" | "reopen"; // 打勾、取消打勾

// 停手多久以后才重新读
export const settleMillis = 1500;
// 手快点了两下：离上一次点不到这么久的不算（第一下很快就做完了的话，第二下会变成取消）
const doubleTapMillis = 500;

// 点了没顺利做完：点的是哪一步、怎么了
export interface TodoTrouble {
  step: TodoStep;
  trouble: StepTrouble;
}

interface TodosState {
  pages: Record<TodoView, TodoPage | null>; // null = 还没读到
  errors: Record<TodoView, string | null>;
  loadingOlder: boolean;
  acting: Record<string, TodoStep>;
  troubles: Record<string, TodoTrouble>; // 按编号
  load: (view: TodoView) => Promise<void>;
  loadOlder: () => Promise<void>;
  tap: (todo: Todo) => Promise<TodoCompletion | null>;
  reopen: (todoId: number) => Promise<TodoCompletion | null>;
  recheck: (todoId: number) => Promise<void>;
}

const isDone = (todo: Todo) => todo.done_at !== null;

const worked = (todo: Todo, step: TodoStep) => isDone(todo) === (step === "complete");

const withTodos = (page: TodoPage, change: (todos: Todo[], group: TodoGroup) => Todo[]): TodoPage => ({
  ...page,
  groups: page.groups.map((group) => ({ ...group, todos: change(group.todos, group) })),
});

// withFirstPage 把重新读到的办完的第一页接上手上往前翻出来的几件。接不上（中间隔着没读到的）就只留这一页，接着往前翻；
// 之间取消了打勾的不留。
export function withFirstPage(held: TodoPage | null, first: TodoPage): TodoPage {
  const newest = first.groups[0]?.todos ?? [];
  const oldest = newest.at(-1)?.done_at;
  const heldTodos = held?.groups[0]?.todos ?? [];
  const ids = new Set(newest.map((todo) => todo.todo_id));
  if (!held || !oldest || first.next_before === null || !heldTodos.some((todo) => ids.has(todo.todo_id))) return first;
  const older = heldTodos.filter((todo) => !ids.has(todo.todo_id) && todo.done_at !== null && todo.done_at <= oldest);
  return older.length ? { ...withTodos(first, (todos) => [...todos, ...older]), next_before: held.next_before } : first;
}

export const useTodos = create<TodosState>((set, get) => {
  const turns: Record<TodoView, number> = { open: 0, done: 0 }; // 第几次读：打了勾、又读过以后，之前发出去的那次读回来是旧的，不要
  let waiting: ReturnType<typeof setTimeout> | undefined; // 等停手以后重新读没办的
  const tapped = new Map<number, number>(); // 上次点是什么时候
  let settlesAt = 0;

  const trouble = (key: string, found: TodoTrouble | null) =>
    set((state) => ({ troubles: found ? { ...state.troubles, [key]: found } : without(state.troubles, key) }));
  // 这一件换成刚读到的样子，位置不动
  const replace = (todo: Todo) =>
    set(({ pages }) => {
      const swap = (page: TodoPage | null) => page && withTodos(page, (todos) => todos.map((held) => (held.todo_id === todo.todo_id ? todo : held)));
      return { pages: { open: swap(pages.open), done: swap(pages.done) } };
    });
  const put = (view: TodoView, page: TodoPage) =>
    set((state) => {
      // 不知道做成没有的：读到了就知道了（没办的一次给全，里面没有就是办完了、删了）
      const read = new Map(page.groups.flatMap((group) => group.todos).map((todo) => [String(todo.todo_id), todo]));
      const troubles = Object.entries(state.troubles).flatMap(([key, found]): [string, TodoTrouble][] => {
        const todo = read.get(key);
        if (found.trouble.kind !== "unsure" || (!todo && (view === "done" || found.step === "reopen"))) return [[key, found]];
        return !todo || worked(todo, found.step) ? [] : [[key, { ...found, trouble: { kind: "notDone" } }]];
      });
      return { pages: { ...state.pages, [view]: page }, errors: { ...state.errors, [view]: null }, troubles: Object.fromEntries(troubles) };
    });

  // step 做一次打勾 / 取消打勾；交回做成了的样子，没做成（说明在 troubles 里）是 null。没收到回答的先查一查：其实做成了也算
  const step = async (todoId: number, which: TodoStep): Promise<TodoCompletion | null> => {
    const key = String(todoId);
    if (get().acting[key]) return null;
    set((state) => ({ acting: { ...state.acting, [key]: which } }));
    trouble(key, null);
    turns.open++;
    turns.done++;
    let outcome: TodoCompletion | null = null;
    try {
      outcome = which === "complete" ? await completeTodo(todoId) : { todo: await reopenTodo(todoId), next: null, message: "" };
    } catch (failure) {
      if (problemOf(failure)) trouble(key, { step: which, trouble: { kind: "problem", message: problemMessage(failure) } });
      else outcome = await lookUp(todoId, which);
    }
    if (outcome) {
      replace(outcome.todo);
      if (which === "complete") settlesAt = Date.now() + settleMillis;
    }
    set((state) => ({ acting: without(state.acting, key) }));
    useChanges.getState().announce(); // 开着的列表、侧栏上的数、对话里的卡片重新读
    return outcome;
  };

  const lookUp = async (todoId: number, which: TodoStep): Promise<TodoCompletion | null> => {
    let found: StepTrouble = { kind: "notDone" };
    try {
      const todo = await getTodo(todoId);
      if (worked(todo, which)) return { todo, next: null, message: todo.done_label ?? "" };
    } catch (failure) {
      found = problemOf(failure) ? { kind: "problem", message: problemMessage(failure) } : { kind: "unsure" };
    }
    trouble(String(todoId), { step: which, trouble: found });
    return null;
  };

  return {
    pages: { open: null, done: null },
    errors: { open: null, done: null },
    loadingOlder: false,
    acting: {},
    troubles: {},

    // load 重新读一份；正在打勾的不读（做完会再叫：announce），刚打了勾的等停手
    load: async (view) => {
      if (Object.keys(get().acting).length) return;
      if (view === "open") {
        clearTimeout(waiting);
        const wait = settlesAt - Date.now();
        if (wait > 0 && get().pages.open) {
          waiting = setTimeout(() => void get().load("open"), wait);
          return;
        }
      }
      const turn = ++turns[view];
      try {
        const page = await listTodos({ state: view });
        if (turn === turns[view]) put(view, view === "done" ? withFirstPage(get().pages.done, page) : page);
      } catch (failure) {
        if (turn === turns[view]) set((state) => ({ errors: { ...state.errors, [view]: problemMessage(failure) } }));
      }
    },

    // loadOlder 往前翻办完的
    loadOlder: async () => {
      const before = get().pages.done?.next_before;
      if (!before || get().loadingOlder) return;
      set({ loadingOlder: true });
      try {
        const older = await listTodos({ state: "done", before });
        const held = get().pages.done;
        if (held?.next_before === before) { // 不是的话，之间从头读过了，这一页接不上
          const ids = new Set(held.groups.flatMap((group) => group.todos).map((todo) => todo.todo_id));
          const more = (older.groups[0]?.todos ?? []).filter((todo) => !ids.has(todo.todo_id));
          put("done", { ...withTodos(held, (todos) => [...todos, ...more]), next_before: older.next_before });
        }
      } catch (failure) {
        set((state) => ({ errors: { ...state.errors, done: problemMessage(failure) } }));
      } finally {
        set({ loadingOlder: false });
      }
    },

    // tap 是点了一件前面的那个勾
    tap: async (todo) => {
      const now = Date.now();
      if (now - (tapped.get(todo.todo_id) ?? 0) < doubleTapMillis) return null;
      tapped.set(todo.todo_id, now);
      return step(todo.todo_id, isDone(todo) ? "reopen" : "complete");
    },

    // reopen 是提示里的「撤销」
    reopen: (todoId) => step(todoId, "reopen"),

    // recheck 看看不知道做成没有的那一件现在怎样
    recheck: async (todoId) => {
      const key = String(todoId);
      const found = get().troubles[key];
      if (found?.trouble.kind !== "unsure") return;
      const outcome = await lookUp(todoId, found.step);
      if (!outcome) return;
      trouble(key, null);
      replace(outcome.todo);
      useChanges.getState().announce();
    },
  };
});
