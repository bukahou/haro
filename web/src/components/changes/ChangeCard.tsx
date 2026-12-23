"use client";

// 一次改动的卡片（对话里、「最近的改动」里是同一张）：加了、改了、删了什么，旧的 → 新的，什么时候提醒，和哪些撞了，现在怎样；
// 能撤销的给按钮，撤不了的写原因。写的都是服务端给的字；同一次改动在别处撤销了，这里跟着变（stores/changes.ts）。
import clsx from "clsx";
import { Bell, CalendarDays, Eye, History, ListTodo, Receipt, Repeat, RotateCcw, Sparkles, TriangleAlert, Undo2, type LucideIcon } from "lucide-react";
import { useTranslations } from "next-intl";
import Link from "next/link";

import type { Change, ChangeItem } from "@/api/generated/model";
import { occurrenceHref } from "@/components/calendar/repeat";
import { Button, Ico, Spinner, Tag, type TagTone } from "@/components/ui";
import { useChanges, type ChangeStep } from "@/stores/changes";

import { FieldChanges, LongText, StepNote } from "./parts";

// 种类、状态以后会加新的值：没见过的用一般的样子
const kindIcons: Record<string, LucideIcon> = { event: CalendarDays, reminder: Bell, expense: Receipt, memory: Sparkles, todo: ListTodo, watch: Eye, fixed_cost: Repeat };
const stateTones: Record<string, TagTone> = { changed: "warn" };

// 那一条的页面；彻底没有内容的、没见过的种类没有
function pageOf(item: ChangeItem): string | null {
  if (item.occurrence) return occurrenceHref(item.occurrence);
  if (item.expense) return `/expenses/${item.expense.expense_id}`;
  if (item.todo) return `/todos/${item.todo.todo_id}`;
  if (item.watch_id) return `/me/watches/${item.watch_id}`;
  if (item.fixed_cost_id) return `/expenses/fixed/${item.fixed_cost_id}`;
  return item.note ? "/me/memory" : null;
}

export function ChangeCard({ change: given, time }: { change: Change; time?: string }) {
  const t = useTranslations("changes");
  const id = given.change_id;
  const change = useChanges((state) => state.known[id]?.change) ?? given;
  const acting = useChanges((state) => state.acting[id]);
  const trouble = useChanges((state) => state.troubles[id]);
  const { step, recheck } = useChanges.getState();
  const { item, undo } = change;
  const conflicts = change.conflicts ?? [];
  const deletion = change.action === "deleted";
  // 还在的才能点进去：删掉的、撤销了的，那一页打不开
  const href = item && !deletion && (change.state === "current" || change.state === "changed") ? pageOf(item) : null;
  // 删除的「撤销」就是把东西找回来，「找回撤销了的删除」就是再删掉它：按钮上写做了会怎样
  const button = (which: ChangeStep, icon: LucideIcon) => (
    <Button small icon={acting === which ? undefined : icon} disabled={!!acting} onClick={() => void step(id, which)}>
      {acting === which && <Spinner />}
      {t(deletion ? `step.${which}Delete` : `step.${which}`)}
    </Button>
  );
  return (
    <div className="res-card change-card">
      <div className="hstack" style={{ alignItems: "flex-start", gap: 12 }}>
        <Ico icon={kindIcons[change.kind] ?? History} tone={deletion ? "neutral" : "accent"} />
        <div className="grow stack" style={{ gap: 6 }}>
          <div className="wrap items-center">
            <span className="b">{change.title}</span>
            {change.state_note && <Tag tone={stateTones[change.state] ?? "neutral"}>{change.state_note}</Tag>}
            {time && <span className="cap num ml-auto">{time}</span>}
          </div>
          {item && (
            <div className={clsx("item", change.state !== "current" && change.state !== "changed" && "gone")}>
              {href ? (
                <Link href={href} className="long-text">
                  {item.label}
                </Link>
              ) : (
                <LongText text={item.label} />
              )}
              {item.detail && <div className="sub">{item.detail}</div>}
              {item.alerts && (
                <div className="sub hstack" style={{ gap: 4 }}>
                  <Bell size={13} className="shrink-0" aria-label={t("alerts")} />
                  {item.alerts}
                </div>
              )}
            </div>
          )}
          <FieldChanges fields={change.fields ?? []} />
          {conflicts.length > 0 && (
            <div className="conflicts">
              <TriangleAlert size={16} className="mt-0.5 shrink-0" aria-hidden />
              <div className="grow">
                {change.conflicts_note}
                {conflicts.map((conflict) => (
                  <div key={`${conflict.event_id}:${conflict.start}`}>{conflict.text}</div>
                ))}
              </div>
            </div>
          )}
          {(undo?.available || undo?.redo_available) && (
            <div className="card-acts">
              {undo.available && button("undo", Undo2)}
              {undo.redo_available && button("redo", RotateCcw)}
              {undo.until_note && <span className="cap">{undo.until_note}</span>}
            </div>
          )}
          {undo?.reason && undo.reason !== change.state_note && <div className="cap">{undo.reason}</div>}
          <StepNote trouble={trouble} said={[undo?.reason, change.state_note]} onRecheck={() => void recheck(id)} />
        </div>
      </div>
    </div>
  );
}
