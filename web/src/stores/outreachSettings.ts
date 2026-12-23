"use client";

// 怎么找你（临时安静、安静时段、每一类走哪条路、早晚的简报几点出、要办的几点催）：这个账号实际用的一份，设置页改，「要办的」「找你的」也看。名字、可选项、默认、说明都是服务端给的。
import { create } from "zustand";

import { getOutreachSettings, updateOutreachSettings } from "@/api/generated/outreach/outreach";
import type { OutreachSettings, OutreachSettingsUpdate } from "@/api/generated/model";
import { problemMessage } from "@/api/problem";

import { nextRead } from "./changes";

interface OutreachSettingsState {
  settings: OutreachSettings | null;
  error: string | null;
  load: () => Promise<void>;
  change: (update: OutreachSettingsUpdate) => Promise<void>; // 只交要改的几项：别的窗口、家里刚改的别的项不会被盖回去
}

let taken = 0; // 收下的是第几次读：先发的后到时，不能盖掉后来的

export const useOutreachSettings = create<OutreachSettingsState>((set) => {
  const take = (settings: OutreachSettings, read: number) => {
    if (read < taken) return;
    taken = read;
    set({ settings, error: null });
  };
  return {
    settings: null,
    error: null,
    load: async () => {
      const read = nextRead();
      try {
        take(await getOutreachSettings(), read);
      } catch (failure) {
        if (read >= taken) set({ error: problemMessage(failure) });
      }
    },
    change: async (update) => {
      const read = nextRead();
      take(await updateOutreachSettings(update), read);
    },
  };
});
