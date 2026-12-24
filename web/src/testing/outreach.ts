// 测试用的「haro 找你」的消息：不说的几项照平常的提醒填。
import type { Outreach, OutreachItem, OutreachTarget } from "@/api/generated/model";

export const targetOf = (screen: string, more: Partial<OutreachTarget> = {}): OutreachTarget => ({ screen, event_id: null, occurrence_start: null, todo_id: null, research_task_id: null, briefing_edition: null, expense_month: null, expense_category: null, service_alert_id: null, watch_id: null, ...more });

export const outreachOf = (id: string, more: Partial<Outreach> = {}): Outreach => ({
  outreach_id: id, kind: "reminder", kind_label: "提醒", target: targetOf("calendar_event", { event_id: "ev1", occurrence_start: "2026-12-24T01:00:00Z" }), owner_lines: null, seen: false, at: "2026-12-23T00:00:00Z",
  important: false, answer: null, answer_label: null, can_acknowledge: false, said_again_at: null, ...more,
});

export const itemOf = (seq: number, more: Partial<Outreach> = {}): OutreachItem => ({ outreach: outreachOf(`o${seq}`, more), text: `第 ${seq} 件`, seq });
