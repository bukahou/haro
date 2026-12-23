"use client";

// 「haro 记得的」那一页：记住的事、从对话里整理的背景、自己写的大段，服务端合成一页给。字都是服务端写好的，这里只存最近一次读到的。
// 改东西的几样都交回结果（Outcome），由画面决定写在哪；没收到回答的（断网）先重新读一次，其实做成了的照做成了算。
import { create } from "zustand";

import { getMemory, markMemorySeen, removeMemoryItem, restoreMemoryItem, updateMemoryItem, updateMemorySettings } from "@/api/generated/memory/memory";
import type { MemoryItem, MemoryItemUpdate, MemoryPage } from "@/api/generated/model";
import { fieldProblemsOf, problemMessage, problemOf, type FieldProblems } from "@/api/problem";
import { without } from "@/lib/without";

import { useAccount } from "./account";
import { useChanges } from "./changes";

// item：改后的那一条（去掉了的是 null）。gone：这一条已经不在了（别处去掉了、彻底删了）：画面上那一行会跟着没，说明要写在别的地方
export type Outcome = { item: MemoryItem | null; message?: undefined } | { item?: undefined; message: string; problems: FieldProblems; gone?: boolean };

interface MemoryState {
  page: MemoryPage | null;
  error: string | null;
  acting: Record<string, true>; // 正在动哪一条（编号；开关是 autoKey）
  load: () => Promise<void>;
  edit: (item: MemoryItem, patch: MemoryItemUpdate) => Promise<Outcome>;
  remove: (itemId: string) => Promise<Outcome>;
  restore: (itemId: string) => Promise<Outcome>;
  setAuto: (auto: boolean) => Promise<Outcome>;
  saw: (itemId: string) => void;
}

export const autoKey = "auto";

// 看过的攒这么久一起交；没交上（没有网络）的过一会儿再交。契约里 MemorySeen.item_ids 一次最多 200 个
const seenGatherMillis = 1200;
const seenRetryMillis = 15_000;
const seenAtMost = 200;

// itemsOf 是这一页上在用的全部几条
export const itemsOf = (page: MemoryPage): MemoryItem[] => page.groups.flatMap((group) => group.items);

export const useMemory = create<MemoryState>((set, get) => {
  let reads = 0; // 第几次读：先发的后到时不要
  const waiting = new Set<string>(); // 看到了、还没交给服务端的
  let timer: ReturnType<typeof setTimeout> | undefined;

  const handLater = (millis: number) => {
    clearTimeout(timer);
    timer = setTimeout(() => void hand(), millis);
  };
  const hand = async () => {
    const ids = [...waiting].slice(0, seenAtMost);
    if (!ids.length) return;
    try {
      const { unseen } = await markMemorySeen({ item_ids: ids });
      ids.forEach((id) => waiting.delete(id));
      // 只记下还有几条没看过：这一次照样摆着，下次打开才收起来
      set(({ page }) => (page ? { page: { ...page, recent: { ...page.recent, unseen } } } : {}));
      void useAccount.getState().refresh();
      if (waiting.size) handLater(seenGatherMillis);
    } catch (failure) {
      if (problemOf(failure)) ids.forEach((id) => waiting.delete(id)); // 服务端说不行：下次看到再交
      else handLater(seenRetryMillis);
    }
  };

  // act 做一样改动；done 是没收到回答时，看重新读到的一页算不算做成了（没做成的 undefined）
  const act = async (key: string, run: () => Promise<MemoryItem | null>, done: (page: MemoryPage) => MemoryItem | null | undefined): Promise<Outcome> => {
    if (get().acting[key]) return { message: "", problems: {} }; // 连点两下：上一下还没做完，什么都不说
    set((state) => ({ acting: { ...state.acting, [key]: true } }));
    try {
      const item = await run();
      useChanges.getState().announce(); // 开着的几处（这一页、搜到的、对话里的卡片）重新读
      return { item };
    } catch (failure) {
      if (!problemOf(failure)) {
        const now = await getMemory().then(done, () => undefined);
        if (now !== undefined) {
          useChanges.getState().announce();
          return { item: now };
        }
      }
      const gone = problemOf(failure)?.status === 404;
      if (gone) useChanges.getState().announce();
      return { message: problemMessage(failure), problems: fieldProblemsOf(failure), gone };
    } finally {
      set((state) => ({ acting: without(state.acting, key) }));
    }
  };

  return {
    page: null,
    error: null,
    acting: {},

    load: async () => {
      const turn = ++reads;
      try {
        const page = await getMemory();
        if (turn === reads) set({ page, error: null });
      } catch (failure) {
        if (turn === reads) set({ error: problemMessage(failure) });
      }
    },

    edit: (item, patch) =>
      act(item.item_id, () => updateMemoryItem(item.item_id, patch), (page) =>
        itemsOf(page).find((one) => one.item_id === item.item_id && (Object.keys(patch) as (keyof MemoryItemUpdate)[]).every((key) => one[key] === patch[key])),
      ),
    remove: (itemId) => act(itemId, () => removeMemoryItem(itemId).then(() => null), (page) => (itemsOf(page).some((one) => one.item_id === itemId) ? undefined : null)),
    restore: (itemId) => act(itemId, () => restoreMemoryItem(itemId), (page) => itemsOf(page).find((one) => one.item_id === itemId)),
    setAuto: async (auto) => {
      const outcome = await act(autoKey, () => updateMemorySettings({ auto }).then(() => null), (page) => (page.auto.enabled === auto ? null : undefined));
      await get().load(); // 开关下面的说明跟着变：读到了再让它能点
      return outcome;
    },

    saw: (itemId) => {
      if (waiting.has(itemId)) return;
      waiting.add(itemId);
      handLater(seenGatherMillis);
    },
  };
});
