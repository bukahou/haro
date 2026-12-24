"use client";

// 新对话里选了文件：点发送之前要看得到几页，得先有一条对话才传得上去。悄悄先建一条（平常的、无痕的各一条），发第一句时就用它；
// 没发就走开的，下次接着用，不在列表里露出来。是哪一条记在这个标签页里（sessionStorage），刷新以后还认得。
import { create } from "zustand";
import { createJSONStorage, persist } from "zustand/middleware";

import { createConversation, listTurns } from "@/api/generated/conversations/conversations";
import type { Conversation } from "@/api/generated/model";
import { problemOf } from "@/api/problem";

export type DraftKind = "usual" | "incognito";
export const draftKindOf = (incognito: boolean): DraftKind => (incognito ? "incognito" : "usual");

interface DraftConversationsState {
  drafts: Partial<Record<DraftKind, Conversation>>;
  open: (kind: DraftKind) => Promise<Conversation>; // 有就用现成的，没有就建一条
  claim: (kind: DraftKind) => Promise<Conversation | undefined>; // 要说第一句了：先建好的那一条，没有、别处已经用掉了的不给
  close: (conversationId: string) => void; // 说了第一句：以后是平常的一条
}

export const useDraftConversations = create<DraftConversationsState>()(
  persist(
    (set, get) => {
      const opening = new Map<DraftKind, Promise<Conversation>>();
      const checked = new Set<string>(); // 这一页建的、看过了的；刷新以前留下的先看还能不能用
      const usable = async (conversation: Conversation) => {
        try {
          const page = await listTurns(conversation.conversation_id);
          return !page.turns.length && !page.answering;
        } catch (failure) {
          if (problemOf(failure)?.code === "not_found") return false; // 别处删了、换了人登录
          throw failure;
        }
      };
      const find = async (kind: DraftKind) => {
        const held = get().drafts[kind];
        if (held && (checked.has(held.conversation_id) || (await usable(held)))) {
          checked.add(held.conversation_id);
          return held;
        }
        const conversation = await createConversation({ incognito: kind === "incognito" });
        checked.add(conversation.conversation_id);
        set((state) => ({ drafts: { ...state.drafts, [kind]: conversation } }));
        return conversation;
      };
      return {
        drafts: {},
        open: (kind) => {
          const found = opening.get(kind) ?? find(kind).finally(() => opening.delete(kind));
          opening.set(kind, found);
          return found;
        },
        claim: async (kind) => {
          const held = await (opening.get(kind) ?? get().drafts[kind]);
          if (!held || (await usable(held))) return held;
          get().close(held.conversation_id); // 复制出来的标签页里记着的是同一条，那边先说了
          return undefined;
        },
        close: (conversationId) =>
          set((state) => ({ drafts: Object.fromEntries(Object.entries(state.drafts).filter(([, draft]) => draft.conversation_id !== conversationId)) })),
      };
    },
    { name: "haro-draft-conversations", storage: createJSONStorage(() => sessionStorage), partialize: ({ drafts }) => ({ drafts }) },
  ),
);
