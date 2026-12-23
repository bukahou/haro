"use client";

// 用哪一档回答（契约 AnswerTier）：能选哪几档、叫什么名字、现在用不用得了都由服务端给。这里存最近一次读到的，用来决定显示不显示开关、
// 按钮上写哪个名字；要换之前再按那条对话读一次（换过去大约多少钱、现在用不用得了）。
import { create } from "zustand";

import { listAnswerTiers } from "@/api/generated/conversations/conversations";
import type { AnswerTier, AnswerTierChoice, AnswerTierList } from "@/api/generated/model";

interface TiersState {
  choices: AnswerTierChoice[]; // 还没读到、服务端没有这个接口时是空的：不显示开关
  load: () => Promise<void>;
  readFor: (conversationId: string | undefined) => Promise<AnswerTierList>;
}

export const useTiers = create<TiersState>((set) => ({
  choices: [],
  load: async () => {
    try {
      set({ choices: (await listAnswerTiers()).choices });
    } catch {
      // 没读到：照上次的，下次打开对话再读
    }
  },
  readFor: async (conversationId) => {
    const list = await listAnswerTiers(conversationId === undefined ? {} : { conversation_id: conversationId });
    set({ choices: list.choices });
    return list;
  },
}));

// knownTier：以后加的、这个版本不认识的一档当成日常（契约）
export const knownTier = (tier: AnswerTier | null | undefined): AnswerTier => (tier === "hard" ? "hard" : "daily");

export const choiceOf = (choices: AnswerTierChoice[], tier: AnswerTier) => choices.find((choice) => choice.tier === tier);

// 说一句、换回答时，难题不给用、想得太久的几种（契约 0.31.0 的表）：可以改用日常。forbidden 在这两处只有「不是管理员」一种
const dailyHelps = new Set(["hard_budget_reached", "monthly_budget_reached", "hard_unavailable", "forbidden", "thinking_timeout"]);
export const canAskDaily = (code: string | null | undefined) => dailyHelps.has(code ?? "");
