// 「问 haro」：在一条日程、一笔账、一个调查、一件要办的页面上点了，到新对话的输入框，已经带着这一条（契约 AboutItem）。
// 地址里只写是哪一条，它叫什么再去读：刷新了还在。
import { CalendarDays, FlaskConical, ListTodo, Receipt, type LucideIcon } from "lucide-react";

import { getEvent } from "@/api/generated/calendar/calendar";
import { getExpense } from "@/api/generated/expenses/expenses";
import { getResearchTask } from "@/api/generated/memory/memory";
import type { ResearchCard, TurnAbout } from "@/api/generated/model";
import { getTodo } from "@/api/generated/todos/todos";
import { problemOf } from "@/api/problem";
import { eventHref } from "@/components/calendar/repeat";

// 编号可能是地址里带来的，放进接口的路径之前转义
interface AboutKind {
  icon: LucideIcon;
  page: (about: TurnAbout) => string;
  readLabel: (id: string) => Promise<string | undefined>;
}

const kinds = {
  event: { icon: CalendarDays, page: (about) => eventHref(about.id, about.occurrence_start), readLabel: async (id) => (await getEvent(encodeURIComponent(id))).title },
  expense: {
    icon: Receipt,
    page: (about) => `/expenses/${encodeURIComponent(about.id)}`,
    readLabel: async (id) => {
      const expense = await getExpense(encodeURIComponent(id));
      return expense.merchant || expense.items[0]?.name;
    },
  },
  research: { icon: FlaskConical, page: (about) => `/me/research/${encodeURIComponent(about.id)}`, readLabel: async (id) => (await getResearchTask(Number(id))).question },
  todo: { icon: ListTodo, page: (about) => `/todos/${encodeURIComponent(about.id)}`, readLabel: async (id) => (await getTodo(Number(id))).title },
} satisfies Record<string, AboutKind>;

export type AboutKindName = keyof typeof kinds;

// kindOf 是哪一种；以后加的、这个版本不认识的是 null
export const kindOf = (about: Pick<TurnAbout, "kind">): (AboutKind & { name: AboutKindName }) | null =>
  Object.hasOwn(kinds, about.kind) ? { ...kinds[about.kind as AboutKindName], name: about.kind as AboutKindName } : null;

// askHref 是「问 haro」去哪；occurrenceStart：重复的日程说的是哪一次
export function askHref(kind: AboutKindName, id: string | number, occurrenceStart?: string | null): string {
  return `/chat/new?${new URLSearchParams({ about: kind, id: String(id), ...(occurrenceStart && { occurrence: occurrenceStart }) }).toString()}`;
}

export function aboutInQuery(query: Pick<URLSearchParams, "get">): TurnAbout | null {
  const [kind, id, occurrence] = ["about", "id", "occurrence"].map((name) => query.get(name));
  if (!kind || !id || !kindOf({ kind })) return null;
  return { kind, id, occurrence_start: occurrence && !Number.isNaN(Date.parse(occurrence)) ? occurrence : null, label: null };
}

export const aboutResearch = (research: ResearchCard): TurnAbout => ({ kind: "research", id: String(research.task_id), occurrence_start: null, label: research.question });

// 带着的那一条叫什么：读到了、已经没有了、没读到（照样能带着问：haro 自己会去看它现在的样子）
export type AboutName = { state: "reading" | "unread" | "gone" } | { state: "read"; label: string };

export async function readAboutName(about: TurnAbout): Promise<AboutName> {
  try {
    const label = await kindOf(about)?.readLabel(about.id);
    return label ? { state: "read", label } : { state: "unread" };
  } catch (failure) {
    return { state: problemOf(failure)?.code === "not_found" ? "gone" : "unread" };
  }
}
