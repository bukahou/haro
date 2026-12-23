"use client";

// 外壳要的账号信息：名字、角色、「等你处理」有几件（侧栏上的红点）。打开时读一次，窗口回到前台时、处理完一项时再读。
// 「今天」按这台设备的时区算（time_zone）。
import { create } from "zustand";

import { getOverview } from "@/api/generated/me/me";
import type { Overview } from "@/api/generated/model";

interface AccountState {
  overview: Overview | null;
  refresh: () => Promise<void>;
}

let asked = 0; // 第几次读；shown 是现在显示的是哪一次的：先发的后到时，不能盖掉后来读到的（刚处理完一件，红点又变回去）
let shown = 0;

export const useAccount = create<AccountState>((set) => ({
  overview: null,
  refresh: async () => {
    const turn = ++asked;
    try {
      const overview = await getOverview({ time_zone: deviceTimeZone() });
      if (turn < shown) return;
      shown = turn;
      set({ overview });
    } catch {
      // 外壳上的名字和红点读不到时先不显示；各页自己会显示出错说明
    }
  },
}));

// 红点上的数，同一件事只在一处数：
//   - 要确认的操作、小票、新终端、新账号都在「等你处理」的总数里（后端算好的），「记账」「我的」上不再各标各的；
//   - 到期了没彻底删成的账号不在那份清单里，标在「账号」上，和要点开才看得到它的「我的」上。
export const waitingCount = (overview: Overview | null): number => overview?.pending?.total ?? 0; // 服务端还没升级时没有这一项

// haro 找你的：没看过的、没确认的各几条（同一条可能两边都算，不能加在一起当成几件）
export const outreachCounts = (overview: Overview | null): { unseen: number; unconfirmed: number } => overview?.outreach ?? { unseen: 0, unconfirmed: 0 };

export const overdueErasures = (overview: Overview | null): number => overview?.admin?.overdue_erasures ?? 0;

// deviceTimeZone 是这台设备的时区（IANA 名字）；浏览器给不出时不带（后端按服务端的时区算）。
export function deviceTimeZone(): string | undefined {
  return Intl.DateTimeFormat().resolvedOptions().timeZone || undefined;
}
