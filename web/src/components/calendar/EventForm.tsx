"use client";

// 新建 / 改一条 haro 自己的日程：标题、全天、开始和结束、重复、提醒（档位和默认的都来自 client-config）、在哪里提醒、要不要紧、地点、备注。
// 校验交给服务端（契约 EventInput），这里只把填的东西换成接口要的样子；服务端指出哪一项不对时（problems），说明显示在那一项下面。
import { Bell, BellRing, MonitorSmartphone } from "lucide-react";
import { useTranslations } from "next-intl";
import { useState } from "react";

import type { CalendarEvent, EventInput } from "@/api/generated/model";
import type { FieldProblems } from "@/api/problem";
import { Button, Chip, Field, FieldError, Toggle } from "@/components/ui";
import { addDays, allDayISO, allDayKeyOf, dayKeyOf, timedISO, timeOf, type DayKey } from "@/lib/calendarDays";
import { useClientConfig } from "@/stores/clientConfig";

import { defaultAlerts, useAlertLabel } from "./alerts";
import { isCustomRule, repeatChoices, useRepeatLabel } from "./repeat";

export interface EventDraft {
  title: string;
  allDay: boolean;
  startDay: DayKey;
  startTime: string;
  endDay: DayKey;
  endTime: string;
  rule: string | null;
  alerts: number[] | null; // null = 还没选过：按服务端给的默认提醒补（存的时候才定下来）
  alertTerminal: boolean;
  alertPhone: boolean;
  important: boolean; // 它的提醒没人应会再说一遍
  location: string;
  notes: string;
}

export function newDraft(day: DayKey): EventDraft {
  return { title: "", allDay: false, startDay: day, startTime: "09:00", endDay: day, endTime: "10:00", rule: null, alerts: null, alertTerminal: true, alertPhone: true, important: false, location: "", notes: "" };
}

// 一条日程（的某一次：start / end 是那一次的）→ 表单
export function draftOf(event: CalendarEvent, start: string, end: string): EventDraft {
  return {
    title: event.title,
    allDay: event.all_day,
    startDay: event.all_day ? allDayKeyOf(start) : dayKeyOf(new Date(start)),
    startTime: event.all_day ? "09:00" : timeOf(start),
    endDay: event.all_day ? addDays(allDayKeyOf(end), -1) : dayKeyOf(new Date(end)),
    endTime: event.all_day ? "10:00" : timeOf(end),
    rule: event.rrule,
    alerts: [...event.alerts],
    alertTerminal: event.alert_terminal,
    alertPhone: event.alert_phone,
    important: event.important ?? false, // 以前的服务端没有这一项
    location: event.location,
    notes: event.notes,
  };
}

// 表单 → 接口（全天的按契约写成 00:00Z、结束是最后一天的第二天）
export function inputOf(draft: EventDraft): EventInput {
  return {
    title: draft.title.trim(),
    all_day: draft.allDay,
    start: draft.allDay ? allDayISO(draft.startDay) : timedISO(draft.startDay, draft.startTime),
    end: draft.allDay ? allDayISO(addDays(draft.endDay, 1)) : timedISO(draft.endDay, draft.endTime),
    rrule: draft.rule,
    alerts: draft.alerts ?? [],
    alert_terminal: draft.alertTerminal,
    alert_phone: draft.alertPhone,
    important: draft.important,
    location: draft.location.trim(),
    notes: draft.notes.trim(),
  };
}

// 提醒那几项（alerts、alerts/0……）的说明合成一句
const alertProblem = (problems: FieldProblems) =>
  Object.entries(problems)
    .filter(([where]) => where === "/alerts" || where.startsWith("/alerts/"))
    .map(([, detail]) => detail)
    .join("；") || null;

export function EventForm({
  initial,
  busy,
  problems = {},
  onSave,
  onCancel,
}: {
  initial: EventDraft;
  busy: boolean;
  problems?: FieldProblems;
  onSave: (draft: EventDraft) => void;
  onCancel: () => void;
}) {
  const t = useTranslations();
  const repeatLabel = useRepeatLabel();
  const alertLabel = useAlertLabel();
  const options = useClientConfig((state) => state.config?.calendar_alert_options) ?? []; // 补空要在选择器外面：每次给一个新的空数组，React 会一直重画
  const defaults = useClientConfig((state) => state.config?.calendar_defaults);
  const importantNote = useClientConfig((state) => state.config?.calendar_important_note);
  const [draft, setDraft] = useState(initial);
  const [openedAt] = useState(() => Date.now());
  const set = (change: Partial<EventDraft>) => setDraft((current) => ({ ...current, ...change }));
  const alerts = draft.alerts ?? defaultAlerts(defaults, draft, openedAt);
  const alertChoices = [...new Set([...options, ...alerts])].sort((a, b) => a - b); // 语音定的、默认的不在档位里也列出来
  const keepCustom = isCustomRule(initial.rule);
  return (
    <form
      className="card"
      onSubmit={(event) => {
        event.preventDefault();
        if (draft.title.trim()) onSave({ ...draft, alerts: draft.alerts ?? defaultAlerts(defaults, draft, Date.now()) });
      }}
    >
      <div className="stack" style={{ gap: 14 }}>
        <Field label={t("calendar.form.title")} error={problems["/title"]}>
          <input className="input" value={draft.title} maxLength={200} placeholder={t("calendar.form.titlePlaceholder")} autoFocus onChange={(event) => set({ title: event.target.value })} />
        </Field>
        <div className="between">
          <span>{t("calendar.allDay")}</span>
          <Toggle on={draft.allDay} onChange={(allDay) => set({ allDay })} label={t("calendar.allDay")} />
        </div>
        <div className="form-grid">
          <Field label={t("calendar.form.start")} error={problems["/start"]}>
            <div className="hstack">
              <input
                className="input"
                type="date"
                value={draft.startDay}
                onChange={(event) => event.target.value && set({ startDay: event.target.value, endDay: draft.endDay < event.target.value ? event.target.value : draft.endDay })}
              />
              {!draft.allDay && <input className="input" type="time" value={draft.startTime} onChange={(event) => set({ startTime: event.target.value })} aria-label={t("calendar.form.startTime")} />}
            </div>
          </Field>
          <Field label={t("calendar.form.end")} error={problems["/end"]}>
            <div className="hstack">
              <input className="input" type="date" value={draft.endDay} min={draft.startDay} onChange={(event) => event.target.value && set({ endDay: event.target.value })} />
              {!draft.allDay && <input className="input" type="time" value={draft.endTime} onChange={(event) => set({ endTime: event.target.value })} aria-label={t("calendar.form.endTime")} />}
            </div>
          </Field>
        </div>
        <Field label={t("calendar.form.repeat")} error={problems["/rrule"]}>
          <select className="input" value={draft.rule ?? ""} onChange={(event) => set({ rule: event.target.value || null })}>
            <option value="">{repeatLabel(null)}</option>
            {repeatChoices.map((rule) => (
              <option key={rule} value={rule}>
                {repeatLabel(rule)}
              </option>
            ))}
            {keepCustom && initial.rule && <option value={initial.rule}>{t("calendar.form.keepRule")}</option>}
          </select>
        </Field>
        <div className="field">
          <span>{t("calendar.form.alerts")}</span>
          <div className="wrap">
            {alertChoices.map((seconds) => (
              <Chip
                key={seconds}
                on={alerts.includes(seconds)}
                onClick={() => set({ alerts: alerts.includes(seconds) ? alerts.filter((value) => value !== seconds) : [...alerts, seconds].sort((a, b) => a - b) })}
              >
                {alertLabel(seconds, draft.allDay)}
              </Chip>
            ))}
          </div>
          {draft.alerts === null && defaults && (
            <span className="cap">
              {alerts.length ? t("calendar.form.defaultAlerts", { alerts: alerts.map((seconds) => alertLabel(seconds, draft.allDay)).join("、") }) : t("calendar.form.noDefaultAlerts")}
            </span>
          )}
          <FieldError message={alertProblem(problems)} />
        </div>
        <div className="field">
          <span>{t("calendar.form.where")}</span>
          <div className="between">
            <span className="hstack">
              <MonitorSmartphone size={18} aria-hidden />
              {t("calendar.alertTerminal")}
            </span>
            <Toggle on={draft.alertTerminal} onChange={(alertTerminal) => set({ alertTerminal })} label={t("calendar.alertTerminal")} />
          </div>
          <div className="between">
            <span className="hstack">
              <Bell size={18} aria-hidden />
              {t("calendar.alertPhone")}
            </span>
            <Toggle on={draft.alertPhone} onChange={(alertPhone) => set({ alertPhone })} label={t("calendar.alertPhone")} />
          </div>
        </div>
        {alerts.length > 0 && (
          <div className="field">
            <div className="between">
              <span className="hstack">
                <BellRing size={18} aria-hidden />
                {t("calendar.important")}
              </span>
              <Toggle on={draft.important} onChange={(important) => set({ important })} label={t("calendar.important")} />
            </div>
            {importantNote && <span className="cap">{importantNote}</span>}
          </div>
        )}
        <Field label={t("calendar.form.location")} error={problems["/location"]}>
          <input className="input" value={draft.location} maxLength={2000} placeholder={t("calendar.form.optional")} onChange={(event) => set({ location: event.target.value })} />
        </Field>
        <Field label={t("calendar.form.notes")} error={problems["/notes"]}>
          <textarea className="input" style={{ minHeight: 80 }} value={draft.notes} maxLength={2000} placeholder={t("calendar.form.optional")} onChange={(event) => set({ notes: event.target.value })} />
        </Field>
      </div>
      <div className="actions">
        <Button kind="solid" type="submit" disabled={busy || !draft.title.trim()}>
          {t("common.save")}
        </Button>
        <Button kind="plain" onClick={onCancel}>
          {t("common.cancel")}
        </Button>
      </div>
    </form>
  );
}
