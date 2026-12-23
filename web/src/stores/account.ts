"use client";

// 外壳要的账号信息：名字、角色、待处理数（管理员的待批准、等主人处理的小票：侧栏上的红点）。打开时读一次，
// 窗口回到前台时、处理完一项时再读。「今天」按这台设备的时区算（time_zone）。
import { create } from "zustand";

import { getOverview } from "@/api/generated/me/me";
import type { Overview } from "@/api/generated/model";

interface AccountState {
  overview: Overview | null;
  refresh: () => Promise<void>;
}

export const useAccount = create<AccountState>((set) => ({
  overview: null,
  refresh: async () => {
    try {
      set({ overview: await getOverview({ time_zone: deviceTimeZone() }) });
    } catch {
      // 外壳上的名字和红点读不到时先不显示；各页自己会显示出错说明
    }
  },
}));

// accountsToHandle 是「账号」一栏等管理员看的：等同意的，和到期了没彻底删成的。
export function accountsToHandle(overview: Overview | null): number {
  return overview?.admin ? overview.admin.pending_accounts + (overview.admin.overdue_erasures ?? 0) : 0;
}

export function pendingCount(overview: Overview | null): number {
  return overview?.admin ? accountsToHandle(overview) + overview.admin.pending_terminals : 0;
}

// 侧栏一栏上的红点：「我的」是管理员的待处理，「记账」是等主人确认或重交的小票（后端算好的数）。
export function sectionBadge(overview: Overview | null, section: string): number {
  switch (section) {
    case "me":
      return pendingCount(overview);
    case "expenses":
      return overview?.expenses?.pending_receipts ?? 0;
  }
  return 0;
}

// deviceTimeZone 是这台设备的时区（IANA 名字）；浏览器给不出时不带（后端按服务端的时区算）。
export function deviceTimeZone(): string | undefined {
  return Intl.DateTimeFormat().resolvedOptions().timeZone || undefined;
}
