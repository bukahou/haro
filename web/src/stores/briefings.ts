"use client";

// 早晚的简报：今天的那几份现在的样子（服务端每次取都照现在的日程重新算），「找你的」最上面看的。
// 有哪几份、开没开、几点出在 stores/outreachSettings.ts。
import { create } from "zustand";

import { getBriefing } from "@/api/generated/outreach/outreach";
import type { Briefing } from "@/api/generated/model";
import { problemMessage } from "@/api/problem";
import { without } from "@/lib/without";

import { nextRead } from "./changes";

interface BriefingsState {
  today: Record<string, Briefing>; // 哪一份（edition）→ 最近一次读到的
  errors: Record<string, string>;
  unfolded: Record<string, boolean>; // 主人自己展开（true）、收起（false）过的，按 foldKeyOf
  load: (edition: string) => Promise<void>;
  fold: (briefing: Briefing, unfolded: boolean) => void;
}

// 收起、展开只管这一天的这一份：第二天的新的一份照平常的来
export const foldKeyOf = ({ edition, date }: Briefing) => `${edition} ${date}`;

export const useBriefings = create<BriefingsState>((set) => {
  const taken: Record<string, number> = {}; // 收下的是第几次读：先发的后到时不要
  return {
    today: {},
    errors: {},
    unfolded: {},

    load: async (edition) => {
      const read = nextRead();
      try {
        const briefing = await getBriefing(encodeURIComponent(edition));
        if (read < (taken[edition] ?? 0)) return;
        taken[edition] = read;
        set((state) => ({ today: { ...state.today, [edition]: briefing }, errors: without(state.errors, edition) }));
      } catch (failure) {
        if (read >= (taken[edition] ?? 0)) set((state) => ({ errors: { ...state.errors, [edition]: problemMessage(failure) } }));
      }
    },

    fold: (briefing, unfolded) => set((state) => ({ unfolded: { ...state.unfolded, [foldKeyOf(briefing)]: unfolded } })),
  };
});
