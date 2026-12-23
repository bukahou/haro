"use client";

// 最近的改动（加了、改了、删了什么）：对话里的卡片和「最近的改动」那一页看的是同一份，在一处撤销了，另一处也跟着变。
// 改动现在怎样、能不能撤都是服务端现算的，这里只存最近一次读到的。
import { create } from "zustand";

import { getChange, listChanges, redoChange, undoChange } from "@/api/generated/changes/changes";
import type { Change, ListChangesParams, UnavailableFeature } from "@/api/generated/model";
import { problemMessage, problemOf } from "@/api/problem";
import { without } from "@/lib/without";

import { useAccount } from "./account";

// 这个网页认得的几类
export const changeKinds = ["event", "reminder", "todo", "expense", "memory", "watch", "fixed_cost"] as const;

// changesOf 是「最近的改动」要看的：只看一类（kind），或者认得的都看；deleted = 只看删掉的。都看的时候也把几类写明：
// 后来加的类别（要办的、盯着的、固定支出）不写明服务端不给
export const changesOf = (kind: (typeof changeKinds)[number] | null, deleted: boolean): ListChangesParams => ({
  kind: kind ? [kind] : [...changeKinds],
  ...(deleted ? { action: ["deleted"] } : {}),
});

export type ChangeStep = "undo" | "redo";

// 点了卡片上的按钮（撤销、找回、再来一次）以后没顺利做完：服务端写明的原因；没收到回答，不知道做成没有（step 是做的哪一步）；
// 没收到回答，但重新读过了，没有做成
export type StepTrouble = { kind: "problem"; message: string } | { kind: "unsure"; step?: ChangeStep } | { kind: "notDone" };

export interface ChangeList {
  filter: ListChangesParams;
  ids: string[] | null; // 新的在前；null = 还没读到
  nextBefore: string | null;
  unavailable: UnavailableFeature[];
  loadingOlder: boolean;
  error: string | null;
}

interface ChangesState {
  known: Record<string, { change: Change; read: number }>;
  acting: Record<string, ChangeStep>;
  troubles: Record<string, StepTrouble>;
  list: ChangeList | null;
  touched: number; // 有东西改了就加一：开着的几页据此重新读（useApi 的 fresh、对话）
  learn: (changes: Change[], read: number) => void;
  announce: () => void;
  step: (changeId: string, step: ChangeStep) => Promise<void>;
  recheck: (changeId: string) => Promise<void>;
  open: (filter: ListChangesParams) => Promise<void>;
  loadOlder: () => Promise<void>;
}

// 读到的先后：发请求前取一个号。先发的后到时，不能盖掉后来读到的（刚撤销完，撤销之前发出去的那次读才回来）
let reads = 0;
export const nextRead = () => ++reads;

const canStep = (change: Change, step: ChangeStep | undefined) => (step === "undo" ? change.undo.available : change.undo.redo_available);

export const useChanges = create<ChangesState>((set, get) => {
  const trouble = (id: string, found: StepTrouble | null) =>
    set((state) => ({ troubles: found ? { ...state.troubles, [id]: found } : without(state.troubles, id) }));
  const patchList = (list: ChangeList, change: Partial<ChangeList>) => {
    if (get().list?.filter === list.filter) set((state) => ({ list: { ...(state.list as ChangeList), ...change } })); // 换了筛选：不要了
  };

  return {
    known: {},
    acting: {},
    troubles: {},
    list: null,
    touched: 0,

    learn: (changes, read) =>
      set((state) => {
        const known = { ...state.known };
        let troubles = state.troubles;
        for (const change of changes) {
          const id = change.change_id;
          if (known[id] && known[id].read > read) continue;
          known[id] = { change, read };
          const trouble = troubles[id];
          if (trouble?.kind === "unsure" && !canStep(change, trouble.step)) troubles = without(troubles, id); // 原来做成了
        }
        return { known, troubles };
      }),

    announce: () => {
      set((state) => ({ touched: state.touched + 1 }));
      void useAccount.getState().refresh(); // 侧栏上的数
    },

    step: async (changeId, step) => {
      if (get().acting[changeId]) return; // 连点两下
      set((state) => ({ acting: { ...state.acting, [changeId]: step } }));
      trouble(changeId, null);
      try {
        const change = await (step === "undo" ? undoChange(changeId) : redoChange(changeId));
        get().learn([change], nextRead());
        get().announce();
      } catch (failure) {
        trouble(changeId, problemOf(failure) ? { kind: "problem", message: problemMessage(failure) } : { kind: "unsure", step });
        await get().recheck(changeId);
      } finally {
        set((state) => ({ acting: without(state.acting, changeId) }));
      }
    },

    // recheck 重新取这一条看它现在怎样。没收到回答的，取到了就知道做成没有；取不到（还没网）就留着原来的说明
    recheck: async (changeId) => {
      const read = nextRead();
      try {
        get().learn([await getChange(changeId)], read);
        if (get().troubles[changeId]?.kind === "unsure") trouble(changeId, { kind: "notDone" });
        get().announce();
      } catch {
        // 说明已经在卡片上了
      }
    },

    // open 读最新的一页：换了筛选从头读；还是同一个筛选的，并到手上的前面（往前翻出来的留着）
    open: async (filter) => {
      if (get().list?.filter !== filter) set({ list: { filter, ids: null, nextBefore: null, unavailable: [], loadingOlder: false, error: null } });
      const list = get().list as ChangeList;
      const read = nextRead();
      try {
        const page = await listChanges(filter);
        get().learn(page.changes, read);
        const newest = page.changes.map((change) => change.change_id);
        const held = get().list?.ids ?? [];
        const joined = held.some((id) => newest.includes(id)); // 接不上（中间隔着没读到的）就只留这一页，接着往前翻
        patchList(list, {
          ids: joined ? [...newest, ...held.filter((id) => !newest.includes(id))] : newest,
          ...(joined ? {} : { nextBefore: page.next_before }),
          unavailable: page.unavailable,
          error: null,
        });
      } catch (failure) {
        patchList(list, { error: problemMessage(failure) });
      }
    },

    loadOlder: async () => {
      const list = get().list;
      if (!list || list.nextBefore === null || list.loadingOlder) return;
      patchList(list, { loadingOlder: true });
      const read = nextRead();
      try {
        const page = await listChanges({ ...list.filter, before: list.nextBefore });
        get().learn(page.changes, read);
        if (get().list?.nextBefore !== list.nextBefore) return patchList(list, { loadingOlder: false }); // 之间从头读过了，这一页接不上
        const held = get().list?.ids ?? [];
        patchList(list, {
          ids: [...held, ...page.changes.map((change) => change.change_id).filter((id) => !held.includes(id))],
          nextBefore: page.next_before,
          loadingOlder: false,
          error: null,
        });
      } catch (failure) {
        patchList(list, { loadingOlder: false, error: problemMessage(failure) });
      }
    },
  };
});

// 动到的那一条的编号（日程、账目、记住的事、要办的、盯着的、固定支出）
const itemIdOf = (change: Change) =>
  change.item?.occurrence?.event.event_id ?? change.item?.expense?.expense_id ?? change.item?.note?.note_id.toString() ?? change.item?.todo?.todo_id.toString() ?? change.item?.watch_id?.toString() ?? change.item?.fixed_cost_id ?? null;

// latestChange 是网页里刚做的那一次改动：删、改的接口不交回改动的编号，从最近的改动里找。没找到是 null。
export async function latestChange(filter: ListChangesParams, itemId: string): Promise<Change | null> {
  const read = nextRead();
  const page = await listChanges(filter);
  useChanges.getState().learn(page.changes, read);
  return page.changes.find((change) => itemIdOf(change) === itemId) ?? null;
}
