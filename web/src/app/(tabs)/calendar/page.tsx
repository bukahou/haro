"use client";

// 日历：月视图（点一天看当天的安排）和列表（今天起 30 天）。haro 自己的日程能改；从系统日历同步进来的只读。
// 重复的日程由后端展开成每一次（occurrences），这里只按天摆；节假日（按账号设的国家）由后端给，月视图里标红。
import clsx from "clsx";
import { Bell, ChevronLeft, ChevronRight, Info, Plus, RefreshCw, Repeat } from "lucide-react";
import Link from "next/link";
import { useFormatter, useTranslations } from "next-intl";
import { useCallback, useMemo, useState } from "react";

import { listHolidays, listOccurrences } from "@/api/generated/calendar/calendar";
import type { Holiday, Occurrence } from "@/api/generated/model";
import { occurrenceHref, useRepeatLabel } from "@/components/calendar/repeat";
import { TodosEntry } from "@/components/todos/TodosEntry";
import { Banner, Button, Empty, Failure, Group, IconButton, Loading, Page, SecTitle, Seg, Tag } from "@/components/ui";
import { addDays, dateOfKey, dayKeyOf, daysOf, monthCells, rangeOf, timeOf, todayKey, truncationNotes, type DayKey } from "@/lib/calendarDays";
import { useApi } from "@/lib/useApi";
import { useAccount } from "@/stores/account";
import { useClientConfig } from "@/stores/clientConfig";

type View = "month" | "list";

// haro 自己的绿色，同步进来的蓝色
const colorOf = (occurrence: Occurrence) => (occurrence.event.source === "haro" ? "var(--accent)" : "var(--blue)");

function OccurrenceRow({ occurrence }: { occurrence: Occurrence }) {
  const t = useTranslations("calendar");
  const repeatLabel = useRepeatLabel();
  const event = occurrence.event;
  const alerts = event.alerts.length ? t("alertCount", { count: event.alerts.length }) : null;
  return (
    <Link className="row" href={occurrenceHref(occurrence)}>
      <span className="ev-time num">
        {event.all_day ? (
          t("allDay")
        ) : (
          <>
            {timeOf(occurrence.start)}
            <br />
            {timeOf(occurrence.end)}
          </>
        )}
      </span>
      <span className="dot" style={{ background: colorOf(occurrence) }} />
      <span className="grow">
        <span className="block">{event.title}</span>
        <span className="ev-src">
          {event.source === "system" ? (
            t("syncedFrom", { name: event.calendar_name ?? "" })
          ) : (
            <>
              {alerts && (
                <>
                  <Bell size={13} aria-hidden />
                  {event.origin === "reminder" ? t("reminder") : alerts}
                </>
              )}
              {occurrence.recurring && (
                <>
                  {alerts && " · "}
                  <Repeat size={13} aria-hidden />
                  {repeatLabel(event.rrule)}
                </>
              )}
              {!alerts && !occurrence.recurring && event.location}
            </>
          )}
        </span>
      </span>
      <span className="chev">
        <ChevronRight size={18} />
      </span>
    </Link>
  );
}

// 重复得很密、没有全列的日程：写明只列到哪天（后面的日子里看不到它，不是没安排）
function TruncationNotes({ occurrences }: { occurrences: Occurrence[] }) {
  const notes = truncationNotes(occurrences);
  if (!notes.length) return null;
  return (
    <div className="mb-3">
      <Banner tone="accent" icon={Info}>
        {notes.map((note) => (
          <div key={note}>{note}</div>
        ))}
      </Banner>
    </div>
  );
}

function DayList({ day, occurrences, holiday }: { day: DayKey; occurrences: Occurrence[]; holiday?: Holiday }) {
  const t = useTranslations("calendar");
  const format = useFormatter();
  return (
    <>
      <div className="between px-1 pt-0.5 pb-2.5">
        <span className="hstack">
          <span className="b">{format.dateTime(dateOfKey(day), { month: "long", day: "numeric", weekday: "short" })}</span>
          {holiday && <Tag tone="danger">{holidayName(t, holiday)}</Tag>}
        </span>
        <Button small href={`/calendar/new?date=${day}`} icon={Plus}>
          {t("new")}
        </Button>
      </div>
      {occurrences.length ? (
        <div className="group">
          {occurrences.map((occurrence) => (
            <OccurrenceRow key={`${occurrence.event.event_id}:${occurrence.start}`} occurrence={occurrence} />
          ))}
        </div>
      ) : (
        <Empty>{t("noEvents")}</Empty>
      )}
    </>
  );
}

// 节假日的名字（后端给的是节假日库里的名字）；补休加上说明
const holidayName = (t: ReturnType<typeof useTranslations<"calendar">>, holiday: Holiday) =>
  holiday.substitute ? t("substituteHoliday", { name: holiday.name }) : holiday.name;

function byDay(occurrences: Occurrence[], from: DayKey, to: DayKey): Map<DayKey, Occurrence[]> {
  const map = new Map<DayKey, Occurrence[]>();
  for (const occurrence of occurrences) {
    for (const day of daysOf(occurrence, from, to)) {
      const list = map.get(day) ?? [];
      list.push(occurrence);
      map.set(day, list);
    }
  }
  // 全天的在前，其余按开始的时刻（接口已经按开始排好，全天的往前提）
  for (const list of map.values()) list.sort((a, b) => Number(b.event.all_day) - Number(a.event.all_day));
  return map;
}

function MonthView({ year, month, selected, onSelect, onMonth }: { year: number; month: number; selected: DayKey; onSelect: (day: DayKey) => void; onMonth: (delta: number | null) => void }) {
  const t = useTranslations("calendar");
  const format = useFormatter();
  const cells = useMemo(() => monthCells(year, month), [year, month]);
  const load = useCallback(() => {
    const range = rangeOf(cells[0], cells[cells.length - 1]);
    return listOccurrences(range);
  }, [cells]);
  const { data, error, loading } = useApi(load, { live: true });
  const days = useMemo(() => byDay(data ?? [], cells[0], cells[cells.length - 1]), [data, cells]);
  // 节假日只是标记：读不到时不标，不挡日程
  const holidays = useApi(useCallback(() => listHolidays({ from: cells[0], to: addDays(cells[cells.length - 1], 1) }), [cells]));
  const holidayOf = useMemo(() => new Map((holidays.data?.days ?? []).map((holiday) => [holiday.date, holiday])), [holidays.data]);
  const today = todayKey();
  const weekdays = cells.slice(0, 7).map((day) => format.dateTime(dateOfKey(day), { weekday: "narrow" }));
  return (
    <div className="cal-layout">
      <div className="card">
        <div className="month-head">
          <h2 className="num">{format.dateTime(new Date(year, month, 1), { year: "numeric", month: "long" })}</h2>
          <Button small kind="plain" onClick={() => onMonth(null)}>
            {t("today")}
          </Button>
          <IconButton icon={ChevronLeft} label={t("prevMonth")} onClick={() => onMonth(-1)} />
          <IconButton icon={ChevronRight} label={t("nextMonth")} onClick={() => onMonth(1)} />
        </div>
        <div className="weekdays">
          {weekdays.map((name, index) => (
            <span key={index}>{name}</span>
          ))}
        </div>
        <div className="days">
          {cells.map((day) => {
            const list = days.get(day) ?? [];
            const other = dateOfKey(day).getMonth() !== month;
            const holiday = holidayOf.get(day);
            return (
              <button
                key={day}
                type="button"
                title={holiday && holidayName(t, holiday)}
                className={clsx("day", other && "other", holiday && "holiday", day === today && "today", day === selected && "sel")}
                onClick={() => onSelect(day)}
                aria-label={t("dayLabel", { day: format.dateTime(dateOfKey(day), { month: "long", day: "numeric" }), count: list.length })}
                aria-pressed={day === selected}
              >
                <span className="n num">{dateOfKey(day).getDate()}</span>
                <span className="dots">
                  {list.slice(0, 3).map((occurrence) => (
                    <i key={`${occurrence.event.event_id}:${occurrence.start}`} style={{ background: colorOf(occurrence) }} />
                  ))}
                </span>
              </button>
            );
          })}
        </div>
        <div className="wrap mt-3">
          <span className="hstack cap">
            <span className="dot" style={{ background: "var(--accent)" }} />
            {t("legendHaro")}
          </span>
          <span className="hstack cap">
            <span className="dot" style={{ background: "var(--blue)" }} />
            {t("legendSynced")}
          </span>
        </div>
      </div>
      <div>
        <TruncationNotes occurrences={data ?? []} />
        {loading ? <Loading /> : data && <DayList day={selected} occurrences={days.get(selected) ?? []} holiday={holidayOf.get(selected)} />}
        <Failure message={error} />
      </div>
    </div>
  );
}

function ListView() {
  const t = useTranslations("calendar");
  const format = useFormatter();
  const from = todayKey();
  const listDays = useClientConfig((state) => state.config?.limits.calendar_list_days); // 后端下发的业务参数；还没读到时是空的
  const to = addDays(from, (listDays ?? 1) - 1);
  const load = useCallback(
    () => (listDays ? listOccurrences(rangeOf(from, to)) : Promise.resolve([])),
    [from, to, listDays],
  );
  const { data, error, loading } = useApi(load, { live: true });
  const days = useMemo(() => [...byDay(data ?? [], from, to).entries()].sort(([a], [b]) => a.localeCompare(b)), [data, from, to]);
  if (loading || !listDays) return <Loading />;
  if (error) return <Failure message={error} />;
  if (!days.length) return <Empty>{t("nothingAhead", { days: listDays })}</Empty>;
  return (
    <>
      <TruncationNotes occurrences={data ?? []} />
      {days.map(([day, list]) => (
        <div key={day}>
          <SecTitle>
            {day === from && `${t("today")} · `}
            {format.dateTime(dateOfKey(day), { month: "long", day: "numeric", weekday: "short" })}
          </SecTitle>
          <div className="group">
            {list.map((occurrence) => (
              <OccurrenceRow key={`${occurrence.event.event_id}:${occurrence.start}`} occurrence={occurrence} />
            ))}
          </div>
        </div>
      ))}
    </>
  );
}

export default function CalendarPage() {
  const t = useTranslations("calendar");
  const [view, setView] = useState<View>("month");
  const todos = useAccount((state) => state.overview?.todos); // 要办的不在日历里：今天到期、过期的在这里说一声
  const now = new Date();
  const [cursor, setCursor] = useState({ year: now.getFullYear(), month: now.getMonth() });
  const [selected, setSelected] = useState<DayKey>(todayKey());
  const moveMonth = (delta: number | null) => {
    if (delta === null) {
      const today = new Date();
      setCursor({ year: today.getFullYear(), month: today.getMonth() });
      setSelected(todayKey());
      return;
    }
    // 选着的那天跟着挪到新的月份（当月就选今天）：只读了这个月的，留在原来那天的话右边会说「没有安排」
    const next = new Date(cursor.year, cursor.month + delta, 1);
    const today = new Date();
    setCursor({ year: next.getFullYear(), month: next.getMonth() });
    setSelected(next.getFullYear() === today.getFullYear() && next.getMonth() === today.getMonth() ? todayKey() : dayKeyOf(next));
  };
  return (
    <Page
      title={t("title")}
      wide
      actions={
        <>
          <Seg<View>
            value={view}
            onChange={setView}
            options={[
              { value: "month", label: t("month") },
              { value: "list", label: t("list") },
            ]}
          />
          <IconButton icon={RefreshCw} label={t("sync.title")} href="/calendar/sync" />
          <Button small href={`/calendar/new?date=${selected}`} icon={Plus}>
            {t("newEvent")}
          </Button>
        </>
      }
    >
      {todos && todos.today + todos.overdue > 0 && (
        <Group className="mb-3">
          <TodosEntry counts={todos} />
        </Group>
      )}
      {view === "month" ? (
        <MonthView
          year={cursor.year}
          month={cursor.month}
          selected={selected}
          onMonth={moveMonth}
          onSelect={(day) => {
            setSelected(day);
            const date = dateOfKey(day);
            if (date.getMonth() !== cursor.month) setCursor({ year: date.getFullYear(), month: date.getMonth() });
          }}
        />
      ) : (
        <ListView />
      )}
    </Page>
  );
}
