"use client";

// 一条日程（?occurrence= 是从哪一次点进来的）。haro 自己的能改、能删：重复的先问改 / 删哪几次（只这一次、这次和以后、全部）；
// 从系统日历同步进来的只能看。
import { AlertTriangle, Pencil, Trash2 } from "lucide-react";
import { useFormatter, useTranslations } from "next-intl";
import { useParams, useRouter, useSearchParams } from "next/navigation";
import { Suspense, useCallback, useState } from "react";

import { deleteEvent, getEvent, updateEvent } from "@/api/generated/calendar/calendar";
import type { CalendarEvent, EditScopeParameter, EventInput } from "@/api/generated/model";
import { fieldProblemsOf, problemMessage, type FieldProblems } from "@/api/problem";
import { useAlertLabel } from "@/components/calendar/alerts";
import { draftOf, EventForm, inputOf } from "@/components/calendar/EventForm";
import { occurrenceHref, useRepeatLabel } from "@/components/calendar/repeat";
import { useConflictNotice } from "@/components/calendar/useConflictNotice";
import { useUndoToast } from "@/components/changes/useUndoToast";
import { AskHaro } from "@/components/chat/AskHaro";
import { confirmDialog, openDialog, showToast } from "@/components/overlay";
import { Banner, Button, Failure, KV, KVRow, Loading, Page, Tag } from "@/components/ui";
import { addDays, allDayKeyOf, dateOfKey, timeOf } from "@/lib/calendarDays";
import { useApi } from "@/lib/useApi";
import { useClientConfig } from "@/stores/clientConfig";

const shift = (iso: string, millis: number) => new Date(Date.parse(iso) + millis).toISOString();

function EventView({ event, start, end, reload }: { event: CalendarEvent; start: string; end: string; reload: () => Promise<boolean> }) {
  const t = useTranslations();
  const format = useFormatter();
  const router = useRouter();
  const repeatLabel = useRepeatLabel();
  const alertLabel = useAlertLabel();
  const showWithUndo = useUndoToast();
  const noticeConflicts = useConflictNotice();
  const importantNote = useClientConfig((state) => state.config?.calendar_important_note);
  const [editing, setEditing] = useState(false);
  const [busy, setBusy] = useState(false);
  const [problems, setProblems] = useState<FieldProblems>({});
  const recurring = event.rrule !== null;

  const save = async (input: EventInput, scope: EditScopeParameter) => {
    setBusy(true);
    try {
      // 重复的都带上改的是哪一次：填的是那一次改完的时间，改「全部」时整个系列挪多少由服务端换算
      const updated = await updateEvent(event.event_id, input, recurring ? { scope, occurrence: start } : undefined);
      showToast(t(`calendar.savedScope.${recurring ? scope : "all"}`));
      setEditing(false);
      // 规则没变时，整个系列跟着这一次挪了同样多：还停在这一次；规则变了，这一次不一定还在，看后端存的
      const same = scope === "all" && updated.rrule !== null && updated.rrule === event.rrule;
      router.replace(occurrenceHref({ event: updated, start: same ? input.start : updated.start, end: updated.end, recurring: updated.rrule !== null }));
      void reload();
      void noticeConflicts(updated);
    } catch (failure) {
      setProblems(fieldProblemsOf(failure));
      showToast(problemMessage(failure));
    } finally {
      setBusy(false);
    }
  };
  const remove = async (scope: EditScopeParameter) => {
    await deleteEvent(event.event_id, scope === "all" ? undefined : { scope, occurrence: start });
    showWithUndo(t(`calendar.deletedScope.${recurring ? scope : "all"}`), { kind: ["event", "reminder"], action: ["deleted"] }, event.event_id);
    router.replace("/calendar");
  };
  // 点「改」时重新读一次：这一页可能开着放了很久，之间在终端、手机上改过的不能盖回去
  const startEditing = async () => {
    setBusy(true);
    if (await reload()) setEditing(true);
    else showToast(t("calendar.readFailed"));
    setBusy(false);
  };
  const askScope = (title: string, danger: boolean, run: (scope: EditScopeParameter) => Promise<void>, note?: string) =>
    openDialog({
      title,
      stacked: true,
      body: (
        <>
          {t("calendar.scopeBody", { title: event.title, rule: repeatLabel(event.rrule) })}
          {note && <div>{note}</div>}
        </>
      ),
      buttons: [
        { label: t("calendar.scope.this"), kind: danger ? "danger" : "outline", run: () => run("this") },
        { label: t("calendar.scope.future"), kind: danger ? "danger" : "outline", run: () => run("future") },
        { label: t("calendar.scope.all"), kind: danger ? "danger" : "outline", run: () => run("all") },
        { label: t("common.cancel"), kind: "plain" },
      ],
    });

  if (editing) {
    return (
      <Page title={t("calendar.editEvent")} back={occurrenceHref({ event, start, end, recurring })}>
        <EventForm
          initial={draftOf(event, start, end)}
          busy={busy}
          problems={problems}
          onCancel={() => setEditing(false)}
          onSave={(draft) => {
            if (!draft.allDay && (!draft.startTime || !draft.endTime)) {
              showToast(t("calendar.timeMissing"));
              return;
            }
            const input = inputOf(draft);
            if (recurring) askScope(t("calendar.editScopeTitle"), false, (scope) => save(input, scope), input.rrule === null ? t("calendar.scopeOnce") : undefined);
            else void save(input, "all");
          }}
        />
      </Page>
    );
  }

  const day = (iso: string) => (event.all_day ? dateOfKey(allDayKeyOf(iso)) : new Date(iso));
  const lastDay = event.all_day ? dateOfKey(addDays(allDayKeyOf(end), -1)) : new Date(end);
  const sameDay = day(start).toDateString() === lastDay.toDateString();
  const dayText = (date: Date) => format.dateTime(date, { year: "numeric", month: "long", day: "numeric", weekday: "short" });
  const when = event.all_day
    ? `${dayText(day(start))}${sameDay ? "" : ` – ${dayText(lastDay)}`} · ${t("calendar.allDay")}`
    : `${dayText(day(start))} ${timeOf(start)} – ${sameDay ? "" : `${dayText(lastDay)} `}${timeOf(end)}`;
  const where = [event.alert_terminal && t("calendar.alertTerminal"), event.alert_phone && t("calendar.alertPhone")].filter(Boolean).join("、");

  return (
    <Page
      title={event.title}
      back="/calendar"
      actions={
        <>
          <AskHaro kind="event" id={event.event_id} occurrenceStart={recurring ? start : null} />
          {event.editable && (
            <Button small icon={Pencil} disabled={busy} onClick={() => void startEditing()}>
              {t("common.edit")}
            </Button>
          )}
        </>
      }
    >
      {!event.editable && (
        <div className="mb-3">
          <Banner icon={AlertTriangle}>{t("calendar.readOnly", { name: event.calendar_name ?? "" })}</Banner>
        </div>
      )}
      <div className="card">
        <KV>
          <KVRow label={t("calendar.form.time")}>
            <span className="num">{when}</span>
          </KVRow>
          {recurring && <KVRow label={t("calendar.form.repeat")}>{repeatLabel(event.rrule)}</KVRow>}
          {event.location && <KVRow label={t("calendar.form.location")}>{event.location}</KVRow>}
          <KVRow label={t("calendar.form.calendar")}>
            <span className="hstack">
              <span className="dot" style={{ background: event.source === "haro" ? "var(--accent)" : "var(--blue)" }} />
              {event.source === "haro" ? t("calendar.legendHaro") : event.calendar_name}
            </span>
          </KVRow>
          {event.editable && (
            <>
              <KVRow label={t("calendar.alertsLabel")}>
                {event.alerts.length ? event.alerts.map((seconds) => alertLabel(seconds, event.all_day)).join("、") : t("calendar.noAlerts")}
                {event.important && (
                  <>
                    {" "}
                    <Tag tone="warn">{t("calendar.important")}</Tag>
                    {event.alerts.length > 0 && importantNote && <span className="cap mt-1 block">{importantNote}</span>}
                  </>
                )}
              </KVRow>
              {event.alerts.length > 0 && <KVRow label={t("calendar.form.where")}>{where || "—"}</KVRow>}
            </>
          )}
          {event.notes && <KVRow label={t("calendar.form.notes")}>{event.notes}</KVRow>}
        </KV>
      </div>
      {event.editable && (
        <div className="actions">
          <Button
            kind="danger"
            icon={Trash2}
            onClick={() =>
              recurring
                ? askScope(t("calendar.deleteScopeTitle"), true, remove)
                : confirmDialog({
                    title: t("calendar.deleteTitle"),
                    body: t("calendar.deleteBody", { title: event.title }),
                    confirm: t("common.delete"),
                    cancel: t("common.cancel"),
                    run: () => remove("all"),
                  })
            }
          >
            {t("common.delete")}
          </Button>
        </div>
      )}
    </Page>
  );
}

function EventDetail() {
  const t = useTranslations("calendar");
  const { eventId } = useParams<{ eventId: string }>();
  const occurrence = useSearchParams().get("occurrence");
  const { data, error, loading, reload } = useApi(useCallback(() => getEvent(eventId), [eventId]), { live: true });
  if (loading) {
    return (
      <Page title={t("event")} back="/calendar">
        <Loading />
      </Page>
    );
  }
  if (!data) {
    return (
      <Page title={t("event")} back="/calendar">
        <Failure message={error} />
      </Page>
    );
  }
  // 这一次的开始和结束（重复的：点进来的那一次，时长和系列一样）。不重复的以读到的为准：地址里的可能是在别处改之前的；
  // 地址里写坏了的不认
  const picked = data.rrule !== null && occurrence && !Number.isNaN(Date.parse(occurrence)) ? occurrence : null;
  const start = picked ?? data.start;
  const end = picked ? shift(picked, Date.parse(data.end) - Date.parse(data.start)) : data.end;
  return <EventView key={`${data.event_id}:${picked ?? ""}`} event={data} start={start} end={end} reload={reload} />;
}

export default function EventPage() {
  return (
    <Suspense>
      <EventDetail />
    </Suspense>
  );
}
