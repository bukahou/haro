"use client";

// haro 找你的消息：主对话里的卡片、「找你的」那一页看的是同一份，在一处点了「知道了」，另一处也跟着变。哪一类、有没有人应、能不能点
// 都是服务端给的，这里只存最近一次读到的。没确认的用服务端的筛选取，不自己翻页挑。
import { create } from "zustand";

import { acknowledgeOutreach, listOutreach, markOutreachSeen } from "@/api/generated/outreach/outreach";
import type { ListOutreachParams, Outreach, OutreachItem, OutreachPage } from "@/api/generated/model";
import { problemMessage, problemOf } from "@/api/problem";
import { without } from "@/lib/without";

import { useAccount } from "./account";
import { nextRead } from "./changes";

export type OutreachView = "all" | "unseen" | "unconfirmed";

const filterOf: Record<OutreachView, ListOutreachParams> = { all: {}, unseen: { unseen: true }, unconfirmed: { unconfirmed: true } };

export interface OutreachList {
  items: OutreachItem[]; // 新的在前
  nextBefore: number | null;
  read: number; // 收下的是第几次读：先发的后到时不要
}

interface OutreachState {
  known: Record<string, { outreach: Outreach; read: number }>;
  acting: Record<string, true>; // 点了「知道了」、还没有回答的
  troubles: Record<string, string>; // 「知道了」没做成的说明
  lists: Partial<Record<OutreachView, OutreachList>>;
  errors: Partial<Record<OutreachView, string>>;
  loadingOlder: OutreachView | null;
  learn: (list: Outreach[], read: number) => void;
  saw: (outreachId: string) => void;
  acknowledge: (outreachId: string) => Promise<void>;
  load: (view: OutreachView) => Promise<void>;
  loadOlder: (view: OutreachView) => Promise<void>;
}

// 看过的攒这么久一起交；没交上（没有网络）的过一会儿再交
const seenGatherMillis = 800;
const seenRetryMillis = 15_000;
// 契约里 OutreachSeen.outreach_ids 一次最多几个
const seenAtMost = 100;

// joinedLists 把刚读到的最新一页并到手上的：这一页盖住的那一段以它为准，更早的留着；中间隔着没读到的就只留这一页。
// keepGone：不再符合筛选的（只看没看过的，看着看着就都看过了）还留在画面上，不从眼前消失。
export function joinedLists(held: OutreachList | undefined, page: OutreachPage, read: number, keepGone: boolean): OutreachList {
  const from = page.next_before ?? 0; // 这一页盖住第几轮以后的
  const fresh = new Set(page.items.map((item) => item.seq));
  const older = (held?.items ?? []).filter((item) => item.seq < from);
  const gone = (held?.items ?? []).filter((item) => item.seq >= from && !fresh.has(item.seq));
  const joined = !!held?.items.some((item) => item.seq >= from);
  if (!held || !joined) return { items: page.items, nextBefore: page.next_before, read };
  const items = [...page.items, ...(keepGone ? gone : []), ...older].sort((a, b) => b.seq - a.seq);
  return { items, nextBefore: older.length ? held.nextBefore : page.next_before, read };
}

export const useOutreach = create<OutreachState>((set, get) => {
  const waiting = new Set<string>(); // 看到了、还没交给服务端的
  const handed = new Set<string>(); // 交过了的：再看到不用再交
  let timer: ReturnType<typeof setTimeout> | undefined;
  let handing = false;
  const handLater = (millis: number) => {
    clearTimeout(timer);
    timer = setTimeout(() => void hand(), millis);
  };
  const hand = async () => {
    const ids = [...waiting].slice(0, seenAtMost);
    if (handing || !ids.length) return;
    handing = true;
    try {
      await markOutreachSeen({ outreach_ids: ids });
      ids.forEach((id) => (waiting.delete(id), handed.add(id)));
      get().learn(ids.flatMap((id) => (get().known[id] ? [{ ...get().known[id].outreach, seen: true }] : [])), nextRead());
      void useAccount.getState().refresh(); // 侧栏上的数
      if (waiting.size) handLater(seenGatherMillis);
    } catch (failure) {
      if (problemOf(failure)) ids.forEach((id) => waiting.delete(id)); // 服务端说不行：下次看到再交
      else handLater(seenRetryMillis);
    } finally {
      handing = false;
    }
  };

  const read = async (view: OutreachView, before: number | null) => {
    const turn = nextRead();
    const page = await listOutreach({ ...filterOf[view], ...(before !== null && { before }) });
    get().learn(page.items.map((item) => item.outreach), turn);
    return { page, turn };
  };

  return {
    known: {},
    acting: {},
    troubles: {},
    lists: {},
    errors: {},
    loadingOlder: null,

    learn: (list, read) =>
      set((state) => {
        const fresh = list.filter((outreach) => !(state.known[outreach.outreach_id]?.read > read));
        return fresh.length ? { known: { ...state.known, ...Object.fromEntries(fresh.map((outreach) => [outreach.outreach_id, { outreach, read }])) } } : state;
      }),

    saw: (outreachId) => {
      if (waiting.has(outreachId) || handed.has(outreachId)) return;
      waiting.add(outreachId);
      if (!handing) handLater(seenGatherMillis);
    },

    acknowledge: async (outreachId) => {
      if (get().acting[outreachId]) return; // 连点两下
      set((state) => ({ acting: { ...state.acting, [outreachId]: true }, troubles: without(state.troubles, outreachId) }));
      try {
        const { outreach } = await acknowledgeOutreach(encodeURIComponent(outreachId));
        if (outreach) get().learn([outreach], nextRead());
        void useAccount.getState().refresh();
        if (get().lists.unconfirmed) await get().load("unconfirmed"); // 应过了：不再摆在最上面
      } catch (failure) {
        set((state) => ({ troubles: { ...state.troubles, [outreachId]: problemMessage(failure) } }));
      } finally {
        set((state) => ({ acting: without(state.acting, outreachId) }));
      }
    },

    load: async (view) => {
      try {
        const { page, turn } = await read(view, null);
        set((state) => {
          const held = state.lists[view];
          if (held && held.read > turn) return state;
          return { lists: { ...state.lists, [view]: joinedLists(held, page, turn, view === "unseen") }, errors: without(state.errors, view) };
        });
      } catch (failure) {
        set((state) => ({ errors: { ...state.errors, [view]: problemMessage(failure) } }));
      }
    },

    loadOlder: async (view) => {
      const list = get().lists[view];
      if (!list || list.nextBefore === null || get().loadingOlder) return;
      set({ loadingOlder: view });
      try {
        const { page } = await read(view, list.nextBefore);
        set((state) => {
          const held = state.lists[view];
          if (held?.nextBefore !== list.nextBefore) return state; // 之间从头读过了，这一页接不上
          return { lists: { ...state.lists, [view]: { ...held, items: [...held.items, ...page.items], nextBefore: page.next_before } }, errors: without(state.errors, view) };
        });
      } catch (failure) {
        set((state) => ({ errors: { ...state.errors, [view]: problemMessage(failure) } }));
      } finally {
        set({ loadingOlder: null });
      }
    },
  };
});

// 从「没看过的」离开以后再来：从头看还没看过的，刚才看完留着的那些不再列
export const forgetSeenList = () => useOutreach.setState((state) => ({ lists: without(state.lists, "unseen") }));
