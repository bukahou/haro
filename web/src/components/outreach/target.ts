// 「haro 找你」的一条点开去哪（契约 OutreachTarget）、在主对话里的锚点。
import type { OutreachTarget } from "@/api/generated/model";
import { eventHref } from "@/components/calendar/repeat";

// openingOf 是点开去哪一页；不认识要去的地方、没给编号的是 null（不能点）。日程带上是哪一次。name 是按钮上的字在 messages 里的键
export function openingOf(target: OutreachTarget | null | undefined): { name: "event" | "todos" | "research" | "briefing" | "receipts" | "watch" | "summary" | "fixedCosts" | "export" | "services" | "service"; href: string } | null {
  switch (target?.screen) {
    case "calendar_event":
      return target.event_id ? { name: "event", href: eventHref(target.event_id, target.occurrence_start) } : null;
    case "todos":
      return { name: "todos", href: target.todo_id ? `/todos/${target.todo_id}` : "/todos" };
    case "research_task":
      return target.research_task_id ? { name: "research", href: `/me/research/${target.research_task_id}` } : null;
    case "briefing": // 以前某一天的没有编号：打不开了
      return target.briefing_edition ? { name: "briefing", href: `/outreach?briefing=${encodeURIComponent(target.briefing_edition)}` } : null;
    case "watch":
      return target.watch_id ? { name: "watch", href: `/me/watches/${target.watch_id}` } : null;
    case "expense_summary": { // 哪个月的统计；说的只有一个分类时带上，点开停在那一类
      const query = new URLSearchParams({ ...(target.expense_month && { month: target.expense_month }), ...(target.expense_category && { category: target.expense_category }) }).toString();
      return { name: "summary", href: `/expenses/stats${query && `?${query}`}` };
    }
    case "fixed_costs":
      return { name: "fixedCosts", href: "/expenses/fixed" };
    case "data_export":
      return { name: "export", href: "/me/export" };
    case "service_alerts": // 几件并成一条的去清单
      return target.service_alert_id ? { name: "service", href: `/me/admin/service-alerts/${target.service_alert_id}` } : { name: "services", href: "/me/admin/service-alerts" };
    case "receipts":
      return { name: "receipts", href: "/expenses/new" }; // 等核对的几张列在交小票那一页
  }
  return null;
}

// 主对话里那一轮的锚点：从「找你的」点过来时翻到那一轮（见 Thread）
const turnMark = "turn-";
export const turnAnchor = (seq: number) => `${turnMark}${seq}`;
export const turnHref = (seq: number) => `/chat/voice#${turnAnchor(seq)}`;

export function seqOfAnchor(hash: string): number | null {
  const seq = hash.startsWith(`#${turnMark}`) ? Number(hash.slice(turnMark.length + 1)) : NaN;
  return Number.isInteger(seq) && seq > 0 ? seq : null;
}
