"use client";

// 后台调查：对话里的卡片和「调查」那一页看的是同一份。查到哪一步、能不能取消、能不能补条件、换不换得了查法都是服务端给的，这里只存最近一次读到的。
import { create } from "zustand";

import { addResearchCondition, cancelResearchTask, changeResearchDepth, getResearchTask, researchAgain } from "@/api/generated/memory/memory";
import type { ResearchDepth, ResearchTask } from "@/api/generated/model";
import { problemMessage, problemOf } from "@/api/problem";
import { without } from "@/lib/without";

import { nextRead, type StepTrouble } from "./changes";

export type ResearchStep = "cancel" | "condition" | "depth" | "again";

// 点了没顺利做完：点的是哪一步、怎么了；done 看重新读到的样子，判断其实做成了没有
interface ResearchTrouble {
  step: ResearchStep;
  trouble: StepTrouble;
  done: (task: ResearchTask) => boolean;
  during?: string; // 说不行的时候查到哪一步：查到下一步了就不再写着那句
}

interface ResearchState {
  tasks: Record<string, { task: ResearchTask; read: number }>;
  errors: Record<string, string>; // 最近一次没读到的说明
  acting: Record<string, ResearchStep>;
  troubles: Record<string, ResearchTrouble>;
  read: (taskId: number) => Promise<void>;
  cancel: (taskId: number) => Promise<boolean>;
  addCondition: (taskId: number, text: string) => Promise<boolean>;
  changeDepth: (taskId: number, to: ResearchDepth) => Promise<boolean>; // 换成仔细查 / 普通的查，查到的都留着
  again: (taskId: number) => Promise<number | null>; // 再查一次：交回新的那一个；没派成是 null
}

// 还在查的没写多久再读（以前的服务端、刚派出去的）、这一次没读到：隔这么久
const fallbackSeconds = 15;

// 状态以后会加新的：写着查到哪一步的，就是还在查
export const isRunning = (task: ResearchTask) => task.status === "queued" || task.status === "running" || !!task.progress;

export const useResearch = create<ResearchState>((set, get) => {
  const put = (task: ResearchTask, read: number) =>
    set((state) => {
      const key = String(task.task_id);
      if ((state.tasks[key]?.read ?? 0) > read) return state; // 先发的后到
      const found = state.troubles[key];
      const settled = found?.trouble.kind === "unsure"; // 不知道做成没有的，读到了就知道了
      const passed = found?.during !== undefined && task.progress?.step !== found.during;
      return {
        tasks: { ...state.tasks, [key]: { task, read } },
        errors: without(state.errors, key),
        troubles: passed ? without(state.troubles, key) : !settled ? state.troubles : found.done(task) ? without(state.troubles, key) : { ...state.troubles, [key]: { ...found, trouble: { kind: "notDone" } } },
      };
    });

  // act 做一步；交回做成了没有（没做成的说明在 troubles 里）。说不行的、没收到回答的都重新读一次
  const act = async (taskId: number, step: ResearchStep, request: () => Promise<ResearchTask>, done: ResearchTrouble["done"]) => {
    const key = String(taskId);
    if (get().acting[key]) return false; // 连点两下
    set((state) => ({ acting: { ...state.acting, [key]: step }, troubles: without(state.troubles, key) }));
    let worked = true;
    try {
      put(await request(), nextRead());
    } catch (failure) {
      const trouble: StepTrouble = problemOf(failure) ? { kind: "problem", message: problemMessage(failure) } : { kind: "unsure" };
      set((state) => ({ troubles: { ...state.troubles, [key]: { step, trouble, done } } }));
      await get().read(taskId);
      const during = get().tasks[key]?.task.progress?.step;
      if (trouble.kind === "problem" && during) set((state) => ({ troubles: { ...state.troubles, [key]: { step, trouble, done, during } } }));
      worked = trouble.kind === "unsure" && !get().troubles[key]; // 其实做成了，只是没收到回答
    }
    set((state) => ({ acting: without(state.acting, key) }));
    return worked;
  };

  return {
    tasks: {},
    errors: {},
    acting: {},
    troubles: {},

    read: async (taskId) => {
      const read = nextRead();
      try {
        put(await getResearchTask(taskId), read);
      } catch (failure) {
        set((state) => ({ errors: { ...state.errors, [String(taskId)]: problemMessage(failure) } }));
      }
    },

    cancel: (taskId) => act(taskId, "cancel", () => cancelResearchTask(taskId), (task) => !isRunning(task)),

    addCondition: (taskId, text) => {
      const same = (task: ResearchTask | undefined) => (task?.conditions ?? []).filter((condition) => condition === text).length;
      const before = same(get().tasks[String(taskId)]?.task);
      return act(taskId, "condition", () => addResearchCondition(taskId, { text }), (task) => same(task) > before);
    },

    changeDepth: (taskId, to) => act(taskId, "depth", () => changeResearchDepth(taskId, { depth: to }), (task) => task.depth === to),

    again: async (taskId) => {
      const key = String(taskId);
      const latest = () => get().tasks[key]?.task.next_task_id ?? null;
      const before = latest();
      let created: number | null = null;
      const request = async () => {
        const task = await researchAgain(taskId);
        created = task.task_id;
        return task;
      };
      if (!(await act(taskId, "again", request, (task) => (task.next_task_id ?? null) !== before))) return null;
      if (created !== null) void get().read(taskId); // 旧的那一个也写着后来又查过了
      return created ?? latest();
    },
  };
});

// watchResearch 在卡片、那一页开着的时候读这个调查：还在查的按服务端说的隔几秒再读，不在前台就停、回来马上读一次，查完就不再读。
// 交回停的办法。
export function watchResearch(taskId: number): () => void {
  const key = String(taskId);
  const visible = () => document.visibilityState === "visible";
  let timer: ReturnType<typeof setTimeout> | undefined;
  let stopped = false;
  const read = async () => {
    clearTimeout(timer);
    await useResearch.getState().read(taskId);
    clearTimeout(timer);
    const { tasks, errors } = useResearch.getState();
    const task = tasks[key]?.task;
    if (stopped || !visible() || (task && !isRunning(task))) return;
    const seconds = errors[key] ? fallbackSeconds : (task?.progress?.refresh_after_seconds ?? fallbackSeconds);
    timer = setTimeout(() => void read(), Math.max(seconds, 1) * 1000);
  };
  const onVisible = () => {
    clearTimeout(timer);
    const task = useResearch.getState().tasks[key]?.task;
    if (visible() && (!task || isRunning(task))) void read();
  };
  onVisible();
  document.addEventListener("visibilitychange", onVisible);
  return () => {
    stopped = true;
    clearTimeout(timer);
    document.removeEventListener("visibilitychange", onVisible);
  };
}
