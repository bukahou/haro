// 选好、还没发出去的图片和文件共用的一套：每条对话一排，按顺序，一次传一份（几份一起传，慢的网络上每份都超时），看得到传了多少，没传成的能重试。
// 放在 store 里：切到别的页再回来还在、还在传。图片是 pictures.ts，文件是 files.ts。
import { create, type StoreApi } from "zustand";

import { problemMessage, problemOf } from "@/api/problem";
import { without } from "@/lib/without";

// 新对话的那一排：对话还没建
export const newConversationTray = "new";

export interface Picked {
  key: string; // 只在这个网页里用
  file: File;
  conversationId: string | null; // 传到哪条对话里；null = 对话还没建
  part: number | null; // 正在传：传了几成（0–1）；null = 没在传
  done: boolean; // 传好了
  trouble: string | null; // 为什么没传成、为什么服务端不要（写好的一句）
  refused: boolean; // 服务端看过、说这一份不行：同一份再传一遍也一样
}

export interface PickResult {
  tooMany: boolean; // 超过一句最多几份，多出来的没加
  tooLarge: boolean; // 有超过大小上限的，没加
}

export interface UploadTrays<T extends Picked> {
  known: Record<string, T>;
  trays: Record<string, string[]>; // 输入框里的，按顺序；已经跟着一句话发出去的不在这里，在那一句里（LiveRequest）
  pick: (tray: string, files: File[]) => PickResult;
  remove: (tray: string, key: string) => void; // 正在传的停掉
  move: (tray: string, from: number, to: number) => void;
  retry: (key: string) => void;
  aim: (tray: string, conversationId: string) => void; // 这一排都传到这条对话里：已经传到别的对话里的重新传
  carry: (conversationId: string) => void; // 新对话的那一排搬到这条对话里
  take: (tray: string) => string[]; // 跟着这一句发出去
  putBack: (tray: string, keys: string[]) => void; // 没发成，放回输入框（排在这一会儿新选的前面）
  reject: (key: string, trouble: string) => void; // 服务端说不在了、不行：要重新传
  release: (keys: string[]) => void;
}

interface UploadKind<Sent extends object> {
  unsent: Sent; // 还没传的时候；传好了是 upload 交回来的
  upload: (conversationId: string, file: File, onProgress: (part: number) => void, signal: AbortSignal) => Promise<Sent>;
  limits: () => { maxBytes: number | undefined; maxCount: number };
}

const settled = (item: Picked | undefined) => !item || item.done || item.trouble !== null;

export function createUploadTrays<Sent extends object>({ unsent, upload, limits }: UploadKind<Sent>) {
  type Item = Picked & Sent;
  const uploads = new Map<string, AbortController>(); // 正在传的，按 key
  const pumping = new Set<string>(); // 正在一份一份传的对话

  return create<UploadTrays<Item>>((set, get) => {
    const patch = (key: string, change: Partial<Item>) =>
      set((state) => (state.known[key] ? { known: { ...state.known, [key]: { ...state.known[key], ...change } } } : state)); // 已经去掉了的不管

    const send = async (item: Item, conversationId: string) => {
      const stop = new AbortController();
      uploads.set(item.key, stop);
      const report = (change: Partial<Item>) => uploads.get(item.key) === stop && patch(item.key, change); // 停掉、改传别处了的，结果不要
      report({ part: 0 } as Partial<Item>);
      try {
        const sent = await upload(conversationId, item.file, (part) => report({ part } as Partial<Item>), stop.signal);
        report({ ...sent, part: null, done: true });
      } catch (failure) {
        report({ part: null, trouble: problemMessage(failure), refused: problemOf(failure)?.status === 400 } as Partial<Item>); // 一份没传成不耽误后面的
      } finally {
        if (uploads.get(item.key) === stop) uploads.delete(item.key);
      }
    };

    // pump 把这条对话里还没传的一份一份传完
    const pump = async (conversationId: string) => {
      if (pumping.has(conversationId)) return;
      pumping.add(conversationId);
      for (;;) {
        const next = Object.values(get().known).find((item) => item.conversationId === conversationId && !settled(item));
        if (!next) break;
        await send(next, conversationId);
      }
      pumping.delete(conversationId);
    };

    const halt = (key: string) => {
      const stop = uploads.get(key);
      uploads.delete(key);
      stop?.abort();
    };

    const release = (keys: string[]) => {
      keys.forEach(halt);
      set((state) => ({ known: keys.reduce(without, state.known) }));
    };

    return {
      known: {},
      trays: {},

      pick: (tray, files) => {
        const { maxBytes, maxCount } = limits();
        const fitting = files.filter((file) => !maxBytes || file.size <= maxBytes);
        const held = get().trays[tray] ?? [];
        const room = Math.max(maxCount - held.length, 0);
        const conversationId = tray === newConversationTray ? null : tray;
        const added = fitting.slice(0, room).map((file): Item => ({ key: crypto.randomUUID(), file, conversationId, part: null, done: false, trouble: null, refused: false, ...unsent }));
        if (added.length) {
          set((state) => ({
            known: { ...state.known, ...Object.fromEntries(added.map((item) => [item.key, item])) },
            trays: { ...state.trays, [tray]: [...held, ...added.map((item) => item.key)] },
          }));
          if (conversationId) void pump(conversationId);
        }
        return { tooMany: fitting.length > room, tooLarge: fitting.length < files.length };
      },

      remove: (tray, key) => {
        set((state) => ({ trays: { ...state.trays, [tray]: (state.trays[tray] ?? []).filter((other) => other !== key) } }));
        release([key]);
      },

      move: (tray, from, to) =>
        set((state) => {
          const keys = [...(state.trays[tray] ?? [])];
          if (to < 0 || to >= keys.length) return state;
          keys.splice(to, 0, ...keys.splice(from, 1));
          return { trays: { ...state.trays, [tray]: keys } };
        }),

      retry: (key) => {
        patch(key, { trouble: null, refused: false } as Partial<Item>);
        const conversationId = get().known[key]?.conversationId;
        if (conversationId) void pump(conversationId);
      },

      aim: (tray, conversationId) => {
        const astray = (get().trays[tray] ?? []).filter((key) => get().known[key]?.conversationId !== conversationId);
        if (!astray.length) return;
        astray.forEach(halt);
        // 服务端说不行的那几份不用再问一遍
        const moved = astray.map((key) => get().known[key]).map((item): Item => ({ ...item, ...unsent, conversationId, part: null, done: false, trouble: item.refused ? item.trouble : null }));
        set((state) => ({ known: { ...state.known, ...Object.fromEntries(moved.map((item) => [item.key, item])) } }));
        void pump(conversationId);
      },

      carry: (conversationId) => {
        const keys = get().trays[newConversationTray] ?? [];
        if (!keys.length) return;
        set((state) => ({ trays: { ...without(state.trays, newConversationTray), [conversationId]: keys } }));
        get().aim(conversationId, conversationId);
      },

      take: (tray) => {
        const keys = get().trays[tray] ?? [];
        if (keys.length) set((state) => ({ trays: without(state.trays, tray) }));
        return keys;
      },

      putBack: (tray, keys) => {
        if (keys.length) set((state) => ({ trays: { ...state.trays, [tray]: [...keys, ...(state.trays[tray] ?? [])] } }));
      },

      reject: (key, trouble) => patch(key, { ...unsent, done: false, trouble } as Partial<Item>),

      release,
    };
  });
}

// whenUploaded 等这几份都有结果（传好了，或者没传成）；stop 触发时不等了
export function whenUploaded<T extends Picked>(store: Pick<StoreApi<UploadTrays<T>>, "getState" | "subscribe">, keys: string[], stop: AbortSignal): Promise<void> {
  const ready = () => stop.aborted || keys.every((key) => settled(store.getState().known[key]));
  if (ready()) return Promise.resolve();
  return new Promise((resolve) => {
    const check = () => {
      if (!ready()) return;
      unsubscribe();
      stop.removeEventListener("abort", check);
      resolve();
    };
    const unsubscribe = store.subscribe(check);
    stop.addEventListener("abort", check);
  });
}
