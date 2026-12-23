"use client";

// 小票：对话里的卡片、记账页、核对那一页看的是同一份。读到哪一步、为什么要看一眼、能不能撤都是服务端给的，这里只存最近一次读到的；
// 还在读的照服务端说的隔几秒再取。入账的那次改动放在 useChanges 里：在「最近的改动」、那笔账上撤销了，这里也跟着变。
import { create } from "zustand";

import { getReceipt } from "@/api/generated/expenses/expenses";
import type { Receipt } from "@/api/generated/model";
import { problemMessage, problemOf } from "@/api/problem";
import { without } from "@/lib/without";

import { useAccount } from "./account";
import { nextRead, useChanges } from "./changes";

interface ReceiptsState {
  known: Record<string, { receipt: Receipt; read: number }>;
  errors: Record<string, { message: string; gone: boolean; missed: number }>; // 最近一次没读到；gone = 不在了（作废了、过期删了）；missed = 连着几次
  resubmitted: Record<string, true>; // 在这里又交了一次的：给的是原来那一张
  undone: Record<string, string>; // 在这里撤销了入账的 → 那次改动的编号（后悔了还能找回）
  finished: string[]; // 打开网页以来，看着它从「在读」变成入了账的：记账页上说一声，给撤销
  learn: (receipts: Receipt[], read: number) => void;
  read: (receiptId: string) => Promise<void>;
  undo: (receipt: Receipt) => Promise<void>;
  redo: (receiptId: string) => Promise<void>;
  dismiss: (receiptId: string) => void;
  forget: (receiptId: string, note: string | null) => void; // 不在了（作废了、过期删了、记账没开）：手上的那份不算了
}

// 这一次没读到、以前的服务端没写隔多久的：隔这么多秒再取
const fallbackSeconds = 5;
const longestWaitTimes = 6; // 一直读不到时越隔越久，最多到平常的这么多倍

export const isReading = (receipt: Receipt) => receipt.status === "parsing" || receipt.refresh_after_seconds != null;

export const useReceipts = create<ReceiptsState>((set, get) => ({
  known: {},
  errors: {},
  resubmitted: {},
  undone: {},
  finished: [],

  learn: (receipts, read) => {
    const { known } = get();
    const fresh = receipts.filter((receipt) => !(known[receipt.receipt_id]?.read > read)); // 先发的后到时不要
    if (!fresh.length) return;
    const done = fresh.filter((receipt) => known[receipt.receipt_id] && isReading(known[receipt.receipt_id].receipt) && !isReading(receipt));
    const filed = done.filter((receipt) => receipt.filing).map((receipt) => receipt.receipt_id);
    set((state) => ({
      known: { ...state.known, ...Object.fromEntries(fresh.map((receipt) => [receipt.receipt_id, { receipt, read }])) },
      errors: fresh.reduce((errors, receipt) => without(errors, receipt.receipt_id), state.errors),
      resubmitted: { ...state.resubmitted, ...Object.fromEntries(fresh.filter((receipt) => receipt.resubmitted).map((receipt) => [receipt.receipt_id, true as const])) },
      undone: fresh.reduce((undone, receipt) => (receipt.filing ? without(undone, receipt.receipt_id) : undone), state.undone),
      finished: filed.length ? [...state.finished.filter((id) => !filed.includes(id)), ...filed] : state.finished,
    }));
    useChanges.getState().learn(fresh.flatMap((receipt) => receipt.filing?.change ?? []), read);
    if (filed.length) useChanges.getState().announce(); // 多了一笔账：开着的账目重新读
    else if (done.length) void useAccount.getState().refresh(); // 「等你处理」多了一件
  },

  read: async (receiptId) => {
    const read = nextRead();
    try {
      get().learn([await getReceipt(receiptId)], read);
    } catch (failure) {
      if (problemOf(failure)?.code === "not_found") return get().forget(receiptId, problemMessage(failure));
      const missed = (get().errors[receiptId]?.missed ?? 0) + 1;
      set((state) => ({ errors: { ...state.errors, [receiptId]: { message: problemMessage(failure), gone: false, missed } } }));
    }
  },

  // undo 撤销入账（合并的是拆开）：小票回到等核对。没做成的说明在 useChanges.troubles 里
  undo: async (receipt) => {
    const change = receipt.filing?.change;
    if (!change) return;
    await useChanges.getState().step(change.change_id, "undo");
    await get().read(receipt.receipt_id);
    if (!get().known[receipt.receipt_id]?.receipt.filing) set((state) => ({ undone: { ...state.undone, [receipt.receipt_id]: change.change_id } }));
  },

  redo: async (receiptId) => {
    const changeId = get().undone[receiptId];
    if (!changeId) return;
    await useChanges.getState().step(changeId, "redo");
    await get().read(receiptId);
  },

  forget: (receiptId, note) =>
    set((state) => ({
      known: without(state.known, receiptId),
      errors: { ...state.errors, [receiptId]: { message: note ?? "", gone: true, missed: 0 } },
      finished: state.finished.filter((id) => id !== receiptId),
    })),

  dismiss: (receiptId) => set((state) => ({ finished: state.finished.filter((id) => id !== receiptId) })),
}));

// watchReceipt 在卡片、那一页开着的时候跟着这张小票：手上没有的先读一次，还在读的隔几秒再取，不在前台就停、回来马上取一次。交回停的办法。
export function watchReceipt(receiptId: string): () => void {
  const visible = () => document.visibilityState === "visible";
  const waiting = () => {
    const { known, errors } = useReceipts.getState();
    const receipt = known[receiptId]?.receipt;
    return !errors[receiptId]?.gone && (!receipt || isReading(receipt));
  };
  let timer: ReturnType<typeof setTimeout> | undefined;
  let stopped = false;
  const again = () => {
    clearTimeout(timer);
    if (stopped || !visible() || !waiting()) return;
    const { known, errors } = useReceipts.getState();
    const seconds = known[receiptId]?.receipt.refresh_after_seconds ?? fallbackSeconds;
    timer = setTimeout(() => void read(), Math.max(seconds, 1) * 1000 * Math.min(1 + (errors[receiptId]?.missed ?? 0), longestWaitTimes));
  };
  const read = async () => {
    clearTimeout(timer);
    await useReceipts.getState().read(receiptId);
    again();
  };
  const onVisible = () => {
    clearTimeout(timer);
    if (visible() && waiting()) void read();
  };
  if (useReceipts.getState().known[receiptId]) again();
  else onVisible();
  document.addEventListener("visibilitychange", onVisible);
  return () => {
    stopped = true;
    clearTimeout(timer);
    document.removeEventListener("visibilitychange", onVisible);
  };
}
