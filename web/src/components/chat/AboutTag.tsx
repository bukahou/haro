"use client";

// 主人这一句带着的是哪一条：输入框上面的一条（能去掉），和说出去以后那句话上面的一条（点了去那一页）。
import { CircleHelp, X } from "lucide-react";
import { useFormatter, useTranslations } from "next-intl";
import Link from "next/link";

import type { TurnAbout } from "@/api/generated/model";
import { allDayKeyOf, dateOfKey } from "@/lib/calendarDays";

import { kindOf, type AboutName } from "./about";

// 重复的日程写上是哪一次。全天的那一次记成 UTC 的零点（契约 Occurrence），照它的日期写，不按这台设备的时区挪
function useOccurrenceDate() {
  const format = useFormatter();
  return (start: string | null) => {
    if (!start || Number.isNaN(Date.parse(start))) return null;
    const at = new Date(start);
    const date = at.getUTCHours() || at.getUTCMinutes() ? at : dateOfKey(allDayKeyOf(at.toISOString()));
    return format.dateTime(date, { month: "long", day: "numeric", weekday: "short" });
  };
}

export function AboutNote({ about, name, onDrop }: { about: TurnAbout; name: AboutName; onDrop: () => void }) {
  const t = useTranslations("chat.about");
  const dateOf = useOccurrenceDate();
  const kind = kindOf(about);
  const Icon = kind?.icon ?? CircleHelp;
  const what = kind ? t(`kinds.${kind.name}`) : t("kinds.other");
  return (
    <div className="following">
      <Icon size={16} className="shrink-0" aria-hidden />
      <span className="ell grow" role="status">
        {name.state === "read" ? t("carrying", { what, label: name.label }) : t(name.state === "gone" ? "carryingGone" : "carryingUnnamed", { what })}
        {about.occurrence_start && ` · ${dateOf(about.occurrence_start)}`}
      </span>
      <button type="button" className="icon-btn mut" onClick={onDrop} aria-label={t("drop")} title={t("drop")}>
        <X size={16} />
      </button>
    </div>
  );
}

// gone：记录里没写名字 = 说的时候就已经没有了；正在说的那一句没写名字只是还没读到
export function AboutSaid({ about, gone }: { about: TurnAbout | null | undefined; gone: boolean }) {
  const t = useTranslations("chat.about");
  const dateOf = useOccurrenceDate();
  if (!about) return null;
  const kind = kindOf(about);
  const Icon = kind?.icon ?? CircleHelp;
  const what = kind ? t(`kinds.${kind.name}`) : t("kinds.other");
  const inner = (
    <>
      <Icon size={14} className="shrink-0" aria-hidden />
      <span className="ell">{about.label ?? (gone ? t("goneThen", { what }) : what)}</span>
      {about.occurrence_start && <span className="shrink-0">{dateOf(about.occurrence_start)}</span>}
    </>
  );
  return kind && about.label ? (
    <Link className="me-about" href={kind.page(about)} aria-label={t("open", { what, label: about.label })}>
      {inner}
    </Link>
  ) : (
    <div className="me-about">{inner}</div>
  );
}
