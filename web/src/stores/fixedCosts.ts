"use client";

// 固定支出：清单、每一条的详情、「等你处理」里填这次多少的，看的是同一份，在一处停了、改了、答了，别处跟着变。字都是服务端写好的，这里只存最近一次读到的。
// 改东西的几样都交回结果（Outcome），由页面决定写在哪；没收到回答的（断网）先查一查，其实做成了的照做成了算。
import { create } from "zustand";

import {
  acceptFixedCostHint, createFixedCost, deleteFixedCost, dismissFixedCostHint, getFixedCost, listFixedCosts, recordFixedCost, updateFixedCost,
} from "@/api/generated/expenses/expenses";
import type { FixedCost, FixedCostInput, FixedCostList, FixedCostPatch, FixedCostRecord } from "@/api/generated/model";
import { fieldProblemsOf, problemMessage, problemOf, type FieldProblems } from "@/api/problem";
import { without } from "@/lib/without";

import { nextRead, useChanges } from "./changes";

// moved = 别处已经动过了（答过了、删了、有一样的了）：几处会重新读，框可能跟着不见，原因要写在别的地方
export type Outcome = { fixedCost: FixedCost | null; message?: undefined } | { fixedCost?: undefined; message: string; problems: FieldProblems; moved: boolean };

// 答一次：这次多少，或者这次没有
export type Answer = Omit<FixedCostRecord, "due_on">;

interface FixedCostsState {
  list: Omit<FixedCostList, "fixed_costs"> | null; // 除了那几条以外的：像固定支出的规律、能选的多久一次、一个月合计；null = 还没读到
  order: string[]; // 清单的先后（服务端给的）
  listError: string | null;
  known: Record<string, { fixedCost: FixedCost; read: number }>;
  missing: Record<string, { message: string; gone: boolean }>; // 最近一次没读到那一条；gone = 不在了
  acting: Record<string, true>; // 在动哪一条（askKey：在答哪一次；规律用它的编号）
  load: () => Promise<void>;
  read: (id: string) => Promise<void>;
  create: (input: FixedCostInput) => Promise<Outcome>;
  change: (id: string, patch: FixedCostPatch) => Promise<Outcome>;
  answer: (id: string, dueOn: string, answer: Answer) => Promise<Outcome>;
  answerHint: (hintId: string, accept: boolean) => Promise<Outcome>;
  remove: (id: string) => Promise<void>;
}

export const askKey = (id: string, dueOn: string) => `${id}:${dueOn}`;

export const useFixedCosts = create<FixedCostsState>((set, get) => {
  let reads = 0; // 清单第几次读：先发的后到时不要

  const learn = (list: FixedCost[], read: number) =>
    set((state) => {
      const fresh = list.filter((one) => !(state.known[one.fixed_cost_id]?.read > read));
      return {
        known: { ...state.known, ...Object.fromEntries(fresh.map((one) => [one.fixed_cost_id, { fixedCost: one, read }])) },
        missing: fresh.reduce((missing, one) => without(missing, one.fixed_cost_id), state.missing),
      };
    });

  // act 做一样改动；done 是没收到回答时看现在算不算做成了（做成了的交回那一条，没做成 undefined）
  const act = async (key: string, run: () => Promise<FixedCost | null>, done: () => Promise<FixedCost | null | undefined>): Promise<Outcome | null> => {
    if (get().acting[key]) return null; // 连点两下
    set((state) => ({ acting: { ...state.acting, [key]: true } }));
    try {
      const fixedCost = await run();
      if (fixedCost) learn([fixedCost], nextRead());
      useChanges.getState().announce();
      return { fixedCost };
    } catch (failure) {
      const lost = problemOf(failure) ? undefined : await done().catch(() => undefined);
      if (lost !== undefined) {
        if (lost) learn([lost], nextRead());
        useChanges.getState().announce();
        return { fixedCost: lost };
      }
      const moved = [404, 409].includes(problemOf(failure)?.status ?? 0);
      if (moved) useChanges.getState().announce();
      return { message: problemMessage(failure), problems: fieldProblemsOf(failure), moved };
    } finally {
      set((state) => ({ acting: without(state.acting, key) }));
    }
  };
  const settled = (outcome: Outcome | null): Outcome => outcome ?? { message: "", problems: {}, moved: false }; // 上一下还没做完：什么都不说

  return {
    list: null,
    order: [],
    listError: null,
    known: {},
    missing: {},
    acting: {},

    load: async () => {
      const turn = ++reads;
      const read = nextRead();
      try {
        const { fixed_costs, ...list } = await listFixedCosts();
        if (turn !== reads) return;
        learn(fixed_costs, read);
        set({ order: fixed_costs.map((one) => one.fixed_cost_id), list, listError: null });
      } catch (failure) {
        if (turn === reads) set({ listError: problemMessage(failure) });
      }
    },

    read: async (id) => {
      const read = nextRead();
      try {
        learn([await getFixedCost(id)], read);
      } catch (failure) {
        const gone = problemOf(failure)?.code === "not_found";
        set((state) => ({ missing: { ...state.missing, [id]: { message: problemMessage(failure), gone } }, known: gone ? without(state.known, id) : state.known }));
      }
    },

    create: async (input) => {
      const before = new Set(get().order);
      return settled(
        await act("new", () => createFixedCost(input), async () => (await listFixedCosts()).fixed_costs.find((one) => !before.has(one.fixed_cost_id) && one.name === input.name.trim())),
      );
    },

    change: async (id, patch) => {
      const before = get().known[id]?.fixedCost.updated_at;
      return settled(
        await act(id, () => updateFixedCost(id, patch), async () => {
          const now = await getFixedCost(id);
          return now.updated_at === before ? undefined : now;
        }),
      );
    },

    answer: async (id, dueOn, answer) =>
      settled(
        await act(askKey(id, dueOn), () => recordFixedCost(id, { ...answer, due_on: dueOn }), async () => {
          const now = await getFixedCost(id);
          return now.asking.some((ask) => ask.due_on === dueOn) || (now.next === dueOn && !now.next_amount) ? undefined : now;
        }),
      ),

    answerHint: async (hintId, accept) =>
      settled(
        await act(
          hintId,
          async () => (accept ? await acceptFixedCostHint(hintId) : (await dismissFixedCostHint(hintId), null)),
          async () => ((await listFixedCosts()).hints.some((hint) => hint.hint_id === hintId) ? undefined : null),
        ),
      ),

    remove: async (id) => {
      await deleteFixedCost(id);
      set((state) => ({ order: state.order.filter((one) => one !== id), known: without(state.known, id) }));
      useChanges.getState().announce();
    },
  };
});
