"use client";

// 日程的提醒：写成给人看的字，和新建时没选提醒按默认补哪几个（几个数由服务端在 client-config 里给，和对话里记日程补的同一套）。
import { useTranslations } from "next-intl";

import type { CalendarDefaults } from "@/api/generated/model";
import { dateOfKey, timedISO, type DayKey } from "@/lib/calendarDays";

const daySeconds = 86_400;
const pad = (value: number) => String(value).padStart(2, "0");

// 全天的从那天 0 点往前算（契约 CalendarDefaults.all_day_alerts）：提前 14400 秒 = 前一天 20:00
export function allDayAlertAt(seconds: number): { days: number; time: string } {
  const days = Math.ceil(seconds / daySeconds);
  const minutes = Math.round((days * daySeconds - seconds) / 60);
  return { days, time: `${pad(Math.floor(minutes / 60))}:${pad(minutes % 60)}` };
}

export function useAlertLabel() {
  const t = useTranslations("calendar.alerts");
  return (seconds: number, allDay: boolean) => {
    if (allDay) return t("allDay", allDayAlertAt(seconds));
    if (seconds === 0) return t("atTime");
    if (seconds % daySeconds === 0) return t("days", { count: seconds / daySeconds });
    if (seconds % 3600 === 0) return t("hours", { count: seconds / 3600 });
    return t("minutes", { count: Math.round(seconds / 60) });
  };
}

// defaultAlerts 是一条新日程没选提醒时该填的：全天的、有钟点的各一套，马上就开始的另一套；响的时间已经过了的不填。
// 重复的看以后的每一次，不因为第一次快到了、过了就换。服务端没给（没开日历、还没读到）是空的。
export function defaultAlerts(
  defaults: CalendarDefaults | null | undefined,
  event: { allDay: boolean; startDay: DayKey; startTime: string; rule: string | null },
  now: number,
): number[] {
  if (!defaults) return [];
  const usual = event.allDay ? defaults.all_day_alerts : defaults.timed_alerts;
  if (event.rule) return usual;
  if (!event.allDay && !event.startTime) return [];
  const starts = event.allDay ? dateOfKey(event.startDay).getTime() : Date.parse(timedISO(event.startDay, event.startTime));
  const soon = !event.allDay && starts - now <= defaults.short_notice_seconds * 1000;
  return (soon ? defaults.short_notice_alerts : usual).filter((seconds) => starts - seconds * 1000 > now);
}
