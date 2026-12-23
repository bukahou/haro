// 侧栏的几栏，和每一栏红点上的数。同一件事只在一处数（见 stores/account.ts）。
import { BellRing, CalendarDays, Inbox, ListTodo, Receipt, User, type LucideIcon } from "lucide-react";

import type { ClientConfig, Overview } from "@/api/generated/model";
import { outreachCounts, overdueErasures, waitingCount } from "@/stores/account";

export interface Section {
  href: string;
  key: "calendar" | "todos" | "expenses" | "me" | "pending" | "outreach"; // 名字在 messages 的 tabs
  icon: LucideIcon;
  badge?: number;
  unconfirmed?: number; // 「找你的」里没确认的几条（和红点上没看过的各数各的）
}

export function sectionsOf(overview: Overview | null, config: ClientConfig | null, pathname: string): Section[] {
  const todosOff = config !== null && !config.todos; // 还没读到时先当成开着：免得读到以后下面的往下挤一格
  const waiting = waitingCount(overview);
  const outreach = outreachCounts(overview);
  const showOutreach = outreach.unseen > 0 || outreach.unconfirmed > 0 || pathname === "/outreach"; // 同上
  const showPending = waiting > 0 || overview?.pending?.partial || pathname === "/pending"; // 没有事的时候不占地方（「我的」里一直有）
  return [
    { href: "/calendar", key: "calendar", icon: CalendarDays },
    ...(todosOff ? [] : [{ href: "/todos", key: "todos", icon: ListTodo } as const]),
    { href: "/expenses", key: "expenses", icon: Receipt },
    { href: "/me", key: "me", icon: User, badge: overdueErasures(overview) },
    ...(showPending ? [{ href: "/pending", key: "pending", icon: Inbox, badge: waiting } as const] : []),
    ...(showOutreach ? [{ href: "/outreach", key: "outreach", icon: BellRing, badge: outreach.unseen, unconfirmed: outreach.unconfirmed } as const] : []),
  ];
}
