"use client";

// 盯着的：清单、每一件的详情、看过的记录看的是同一份，在一处停了、改了，别处跟着变。字都是服务端写好的，这里只存最近一次读到的。
//
// 盯一件、改盯什么时服务端当场去看一次，可能要等一分钟：填的东西和「正在看」存在这里，离开那一页接着等，回来还看得到；没成的，填的东西和原因也留着。
// 没收到回答的（断网、手机把网页停了、点了取消）先查一查：其实做成了的照做成了算。
import { create } from "zustand";

import messages from "../../messages/zh.json";

import { createWatchLooking, updateWatchLooking } from "@/api/watches";
import { deleteWatch, getWatch, listWatchChecks, listWatches, updateWatch } from "@/api/generated/watches/watches";
import type { Watch, WatchCheck, WatchCheckPage, WatchInput, WatchOptions, WatchPatch } from "@/api/generated/model";
import { fieldProblemsOf, problemMessage, problemOf, type FieldProblems } from "@/api/problem";
import { showToast } from "@/components/overlay";
import { looksAgain, type WatchDraft } from "@/components/watches/draft";
import { without } from "@/lib/without";

import { nextRead, useChanges } from "./changes";

export type AttemptKey = "new" | number; // 新建的，或者在改哪一件

// Attempt 是交上去的一次：还在等，或者没成
export interface Attempt {
  draft: WatchDraft;
  waiting: boolean;
  looking: boolean; // 服务端当场去看：等得久，写明在做什么、能取消
  settling: "cancelled" | "lost" | null; // 点了取消、连接断了：在查做成了没有
  startedAt: number;
  problems: FieldProblems;
  message: string | null; // 整体的说明
}

export interface CheckList {
  checks: WatchCheck[]; // 新的在前
  nextBefore: number | null;
}

interface WatchesState {
  order: number[] | null; // 清单的先后（服务端给的）；null = 还没读到
  options: WatchOptions | null;
  listError: string | null;
  known: Record<string, { watch: Watch; read: number }>;
  missing: Record<string, { message: string; gone: boolean }>; // 最近一次没读到那一件；gone = 不在了
  attempts: Record<string, Attempt>;
  made: Watch | null; // 刚盯上的那件：给他看一眼盯对了没有
  acting: Record<string, true>; // 在停、在重开、在答到期了的
  checks: Record<string, CheckList>; // 按 checksKey
  checkErrors: Record<string, string>;
  loadingOlder: string | null;
  load: () => Promise<void>;
  read: (watchId: number) => Promise<void>;
  create: (draft: WatchDraft, input: WatchInput) => Promise<void>;
  change: (watchId: number, draft: WatchDraft, patch: WatchPatch) => Promise<void>;
  cancel: (key: AttemptKey) => void;
  forget: (key: AttemptKey) => void;
  setPaused: (watchId: number, paused: boolean) => Promise<string | null>;
  letGo: (watchId: number) => Promise<string | null>;
  remove: (watchId: number) => Promise<void>;
  loadChecks: (watchId: number, changedOnly: boolean) => Promise<void>;
  loadOlderChecks: (watchId: number, changedOnly: boolean) => Promise<void>;
}

export const checksKey = (watchId: number, changedOnly: boolean) => `${watchId}${changedOnly ? ":changed" : ""}`;

// joinedChecks 把重新读到的最新一页接上往前翻出来的；中间隔着没读到的就只留这一页
export function joinedChecks(held: CheckList | undefined, page: WatchCheckPage): CheckList {
  const oldest = page.checks.at(-1)?.check_id;
  const older = held && page.next_before !== null && oldest !== undefined && held.checks.some((check) => check.check_id >= oldest) ? held.checks.filter((check) => check.check_id < oldest) : [];
  return older.length ? { checks: [...page.checks, ...older], nextBefore: held!.nextBefore } : { checks: page.checks, nextBefore: page.next_before };
}

// 表单开着的是哪一个：等到了结果时人不在那一页，就在下面说一声
let formOpen: AttemptKey | null = null;
export function openForm(key: AttemptKey): () => void {
  formOpen = key;
  return () => {
    if (formOpen === key) formOpen = null;
    if (key === "new" && useWatches.getState().made) useWatches.setState({ made: null });
  };
}

// 连接刚断：网络多半一会儿就回来，隔几秒再问，问几次还不行才说不知道
const reconnectTries = 3;
const reconnectMillis = 3000;
async function afterReconnecting<T>(ask: () => Promise<T>): Promise<T> {
  for (let tries = 1; ; tries++) {
    try {
      return await ask();
    } catch (failure) {
      if (problemOf(failure) || tries >= reconnectTries) throw failure;
      await new Promise((resolve) => setTimeout(resolve, reconnectMillis));
    }
  }
}

const texts = messages.watches.attempt;
const said = (text: string, what: string) => text.replace("{what}", what);

export const useWatches = create<WatchesState>((set, get) => {
  const stops = new Map<AttemptKey, AbortController>();
  let reads = 0; // 清单第几次读：先发的后到时不要

  const learn = (watches: Watch[], read: number) =>
    set((state) => {
      const fresh = watches.filter((watch) => !(state.known[watch.watch_id]?.read > read));
      return {
        known: { ...state.known, ...Object.fromEntries(fresh.map((watch) => [watch.watch_id, { watch, read }])) },
        missing: fresh.reduce((missing, watch) => without(missing, String(watch.watch_id)), state.missing),
      };
    });
  const patch = (key: AttemptKey, change: Partial<Attempt>) => set((state) => ({ attempts: { ...state.attempts, [key]: { ...state.attempts[key], ...change } } }));

  // send 交一次，等结果；done 是没收到回答时查做成了没有（做成了的交回那一件）
  const send = async (key: AttemptKey, draft: WatchDraft, looking: boolean, request: (signal: AbortSignal) => Promise<Watch>, done: () => Promise<Watch | null>) => {
    if (get().attempts[key]?.waiting) return; // 连点两下
    const stop = new AbortController();
    stops.set(key, stop);
    set((state) => ({ attempts: { ...state.attempts, [key]: { draft, waiting: true, looking, settling: null, startedAt: Date.now(), problems: {}, message: null } } }));
    let watch: Watch | null = null;
    let message: string | null = null;
    let problems: FieldProblems = {};
    try {
      watch = await request(stop.signal);
    } catch (failure) {
      if (problemOf(failure)) {
        problems = fieldProblemsOf(failure);
        message = problemMessage(failure);
      } else {
        if (!stop.signal.aborted) patch(key, { settling: "lost" });
        try {
          watch = await afterReconnecting(done);
          message = stop.signal.aborted ? null : texts.notDone;
        } catch (missed) {
          message = problemOf(missed) ? problemMessage(missed) : texts.unsure;
        }
      }
    }
    stops.delete(key);
    if (!watch) {
      patch(key, { waiting: false, settling: null, problems, message });
      if (stop.signal.aborted && message === null) showToast(texts[key === "new" ? "cancelled" : "changeCancelled"]);
      else if (formOpen !== key) showToast(said(texts[key === "new" ? "failed" : "changeFailed"], draft.what));
      void get().load(); // 能盯哪几种可能变了（授权过期了……）
      if (key !== "new") void get().read(key); // 在别处删了的
      return;
    }
    learn([watch], nextRead());
    set((state) => ({ attempts: without(state.attempts, String(key)), ...(key === "new" && formOpen === "new" && { made: watch }) }));
    if (formOpen !== key) showToast(said(texts[key === "new" ? "made" : "changed"], watch.what));
    useChanges.getState().announce();
    void get().load();
  };

  // act 改一件的一小项，交回没做成的说明；done 是没收到回答时看现在这样算不算做成了
  const act = async (watchId: number, change: WatchPatch, done: (watch: Watch) => boolean): Promise<string | null> => {
    if (get().acting[watchId]) return null;
    set((state) => ({ acting: { ...state.acting, [watchId]: true } }));
    try {
      learn([await updateWatch(watchId, change)], nextRead());
      useChanges.getState().announce();
      return null;
    } catch (failure) {
      await get().read(watchId); // 没收到回答的：看看现在怎样；在别处删了的也知道了
      const now = get().known[watchId]?.watch;
      return now && done(now) && !problemOf(failure) ? null : problemMessage(failure);
    } finally {
      set((state) => ({ acting: without(state.acting, String(watchId)) }));
    }
  };

  return {
    order: null,
    options: null,
    listError: null,
    known: {},
    missing: {},
    attempts: {},
    made: null,
    acting: {},
    checks: {},
    checkErrors: {},
    loadingOlder: null,

    load: async () => {
      const turn = ++reads;
      const read = nextRead();
      try {
        const list = await listWatches();
        if (turn !== reads) return;
        learn(list.watches, read);
        set({ order: list.watches.map((watch) => watch.watch_id), options: list.options, listError: null });
      } catch (failure) {
        if (turn === reads) set({ listError: problemMessage(failure) });
      }
    },

    read: async (watchId) => {
      const read = nextRead();
      try {
        learn([await getWatch(watchId)], read);
      } catch (failure) {
        const gone = problemOf(failure)?.code === "not_found";
        set((state) => ({ missing: { ...state.missing, [watchId]: { message: problemMessage(failure), gone } }, known: gone ? without(state.known, String(watchId)) : state.known }));
      }
    },

    create: (draft, input) => {
      const before = new Set(get().order ?? []);
      return send("new", draft, true, (signal) => createWatchLooking(input, signal), async () => {
        const list = await listWatches();
        return list.watches.find((watch) => !before.has(watch.watch_id) && watch.what === input.what) ?? null;
      });
    },

    change: (watchId, draft, changes) => {
      const before = get().known[watchId]?.watch.updated_at;
      return send(watchId, draft, looksAgain(draft.kind, changes), (signal) => updateWatchLooking(watchId, changes, signal), async () => {
        const watch = await getWatch(watchId);
        return watch.updated_at === before ? null : watch;
      });
    },

    cancel: (key) => {
      if (!get().attempts[key]?.waiting) return;
      patch(key, { settling: "cancelled" });
      stops.get(key)?.abort();
    },

    forget: (key) => !get().attempts[key]?.waiting && set((state) => ({ attempts: without(state.attempts, String(key)) })),

    // setPaused 停下、重开；letGo 到期了的不盯了，不再问。都交回没做成的说明
    setPaused: (watchId, paused) => act(watchId, { paused }, (watch) => watch.can_resume === paused),
    letGo: (watchId) => act(watchId, { let_go: true }, () => false), // 从那一件上看不出来：没收到回答就照实说

    remove: async (watchId) => {
      await deleteWatch(watchId);
      set((state) => ({ order: state.order?.filter((id) => id !== watchId) ?? null, known: without(state.known, String(watchId)) }));
      useChanges.getState().announce();
    },

    loadChecks: async (watchId, changedOnly) => {
      const key = checksKey(watchId, changedOnly);
      try {
        const page = await listWatchChecks(watchId, { changed: changedOnly });
        set((state) => ({ checks: { ...state.checks, [key]: joinedChecks(state.checks[key], page) }, checkErrors: without(state.checkErrors, key) }));
      } catch (failure) {
        set((state) => ({ checkErrors: { ...state.checkErrors, [key]: problemMessage(failure) } }));
      }
    },

    loadOlderChecks: async (watchId, changedOnly) => {
      const key = checksKey(watchId, changedOnly);
      const before = get().checks[key]?.nextBefore;
      if (before == null || get().loadingOlder) return;
      set({ loadingOlder: key });
      try {
        const page = await listWatchChecks(watchId, { changed: changedOnly, before });
        set((state) => {
          const held = state.checks[key];
          if (held?.nextBefore !== before) return state; // 之间从头读过了，这一页接不上
          return { checks: { ...state.checks, [key]: { checks: [...held.checks, ...page.checks], nextBefore: page.next_before } }, checkErrors: without(state.checkErrors, key) };
        });
      } catch (failure) {
        set((state) => ({ checkErrors: { ...state.checkErrors, [key]: problemMessage(failure) } }));
      } finally {
        set({ loadingOlder: null });
      }
    },
  };
});
