"use client";

// 选好、还没发出去的图片：每条对话一排，按顺序。选了就开始传（一次传一张：几张一起传，慢的网络上每张都超时），看得到传了多少，
// 没传成的能重试；发出去以后还没传完的接着传，传好了才说这一句（chat.ts）。放在 store 里：切到别的页再回来，图还在、还在传。
import { create } from "zustand";

import { uploadPicture } from "@/api/attachments";
import { problemMessage } from "@/api/problem";
import { without } from "@/lib/without";

import { useClientConfig } from "./clientConfig";

// 新对话的那一排：发出第一句时对话才建，建好了搬过去（carry）再传
export const newConversationTray = "new";

export interface Picture {
  key: string; // 只在这个网页里用
  file: File;
  url: string; // 本机的图（blob:），放掉之前能看
  conversationId: string | null; // 传到哪条对话里；null = 对话还没建
  part: number | null; // 正在传：传了几成（0–1）；null = 没在传
  attachmentId: string | null; // 传好了
  trouble: string | null; // 为什么没传成、为什么服务端不要（写好的一句）
}

export interface PickResult {
  tooMany: boolean; // 超过一句最多几张，多出来的没加
  tooLarge: boolean; // 有超过大小上限的，没加
}

interface PicturesState {
  known: Record<string, Picture>;
  trays: Record<string, string[]>; // 输入框里的，按顺序；已经跟着一句话发出去的不在这里，在那一句里（LiveRequest.pictures）
  pick: (tray: string, files: File[]) => PickResult;
  remove: (tray: string, key: string) => void;
  move: (tray: string, from: number, to: number) => void;
  retry: (key: string) => void;
  carry: (conversationId: string) => void; // 新对话建好了：图搬过去，开始传
  take: (tray: string) => string[]; // 跟着这一句发出去
  putBack: (tray: string, keys: string[]) => void; // 没发成，放回输入框（排在这一会儿新选的前面）
  reject: (key: string, trouble: string) => void; // 服务端说这一张不行：要重新传
  release: (keys: string[]) => void;
}

const uploads = new Map<string, AbortController>(); // 正在传的，按图的 key
const pumping = new Set<string>(); // 正在一张一张传的对话

const settled = (picture: Picture | undefined) => !picture || picture.attachmentId !== null || picture.trouble !== null;

export const usePictures = create<PicturesState>((set, get) => {
  const patch = (key: string, change: Partial<Picture>) =>
    set((state) => (state.known[key] ? { known: { ...state.known, [key]: { ...state.known[key], ...change } } } : state)); // 已经去掉了的不管

  const upload = async (picture: Picture, conversationId: string) => {
    const stop = new AbortController();
    uploads.set(picture.key, stop);
    patch(picture.key, { part: 0 });
    try {
      const { attachment_id: attachmentId } = await uploadPicture(conversationId, picture.file, (part) => patch(picture.key, { part }), stop.signal);
      patch(picture.key, { part: null, attachmentId });
    } catch (failure) {
      patch(picture.key, { part: null, trouble: problemMessage(failure) }); // 一张没传成不耽误后面的
    } finally {
      uploads.delete(picture.key);
    }
  };

  // pump 把这条对话里还没传的一张一张传完
  const pump = async (conversationId: string) => {
    if (pumping.has(conversationId)) return;
    pumping.add(conversationId);
    for (;;) {
      const next = Object.values(get().known).find((picture) => picture.conversationId === conversationId && !settled(picture));
      if (!next) break;
      await upload(next, conversationId);
    }
    pumping.delete(conversationId);
  };

  const release = (keys: string[]) => {
    for (const key of keys) {
      uploads.get(key)?.abort();
      const url = get().known[key]?.url;
      if (url) URL.revokeObjectURL(url);
    }
    set((state) => ({ known: keys.reduce(without, state.known) }));
  };

  return {
    known: {},
    trays: {},

    pick: (tray, files) => {
      const limits = useClientConfig.getState().config?.limits;
      const maxBytes = limits?.attachment_max_bytes;
      const fitting = files.filter((file) => !maxBytes || file.size <= maxBytes);
      const held = get().trays[tray] ?? [];
      const room = Math.max((limits?.message_max_attachments ?? 1) - held.length, 0); // 以前的服务端没有这一项：一句一张
      const conversationId = tray === newConversationTray ? null : tray;
      const added = fitting
        .slice(0, room)
        .map((file): Picture => ({ key: crypto.randomUUID(), file, url: URL.createObjectURL(file), conversationId, part: null, attachmentId: null, trouble: null }));
      if (added.length) {
        set((state) => ({
          known: { ...state.known, ...Object.fromEntries(added.map((picture) => [picture.key, picture])) },
          trays: { ...state.trays, [tray]: [...held, ...added.map((picture) => picture.key)] },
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
      patch(key, { trouble: null });
      const conversationId = get().known[key]?.conversationId;
      if (conversationId) void pump(conversationId);
    },

    carry: (conversationId) => {
      const keys = get().trays[newConversationTray] ?? [];
      if (!keys.length) return;
      set((state) => ({
        known: { ...state.known, ...Object.fromEntries(keys.map((key) => [key, { ...state.known[key], conversationId }])) },
        trays: { ...without(state.trays, newConversationTray), [conversationId]: keys },
      }));
      void pump(conversationId);
    },

    take: (tray) => {
      const keys = get().trays[tray] ?? [];
      if (keys.length) set((state) => ({ trays: without(state.trays, tray) }));
      return keys;
    },

    putBack: (tray, keys) => {
      if (keys.length) set((state) => ({ trays: { ...state.trays, [tray]: [...keys, ...(state.trays[tray] ?? [])] } }));
    },

    reject: (key, trouble) => patch(key, { attachmentId: null, trouble }),

    release,
  };
});

export const picturesOf = (keys: string[]): Picture[] => keys.flatMap((key) => usePictures.getState().known[key] ?? []);

// whenUploaded 等这几张都有结果（传好了，或者没传成）；stop 触发时不等了
export function whenUploaded(keys: string[], stop: AbortSignal): Promise<void> {
  const ready = () => stop.aborted || keys.every((key) => settled(usePictures.getState().known[key]));
  if (ready()) return Promise.resolve();
  return new Promise((resolve) => {
    const check = () => {
      if (!ready()) return;
      unsubscribe();
      stop.removeEventListener("abort", check);
      resolve();
    };
    const unsubscribe = usePictures.subscribe(check);
    stop.addEventListener("abort", check);
  });
}
