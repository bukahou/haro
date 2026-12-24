// 测试用的早晚简报：不说的几项照早上那份、开着、已经出了、现在该看它的填。
import type { Briefing, BriefingSetting } from "@/api/generated/model";

export const briefingOf = (more: Partial<Briefing> = {}): Briefing => ({
  edition: "morning", title: "早上的简报", date: "2026-12-23", empty_note: null, outreach_id: "briefing-2026-12-23-morning", refresh_after_seconds: null, current: true, state_note: null,
  sections: [
    { kind: "schedule", label: "今天的安排", lines: [{ text: "10:00 看牙医", target: { screen: "calendar_event", event_id: "ev1", occurrence_start: "2026-12-23T01:00:00Z", todo_id: null, research_task_id: null, briefing_edition: null, watch_id: null, expense_month: null, expense_category: null, service_alert_id: null } }], more_note: "还有 2 件" },
    { kind: "weather", label: "天气", lines: [{ text: "要带伞，降水概率 70%", target: null }], more_note: null },
  ],
  ...more,
});

export const briefingSettingOf = (more: Partial<BriefingSetting> = {}): BriefingSetting => ({
  edition: "morning", label: "早上的简报", note: "今天的安排、要办的", enabled: true, time: "07:00", default_time: "07:00", earliest: "04:00", latest: "11:30", is_default: true, phone_alert: null, ...more,
});
