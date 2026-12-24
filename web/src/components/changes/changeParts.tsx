"use client";

// 改动卡片（ChangeCard）和几条日程的那一张（EventGroupCard）共用：这次改动现在怎样、点得进去的是哪一页、动到的那一条怎么写、撤销和找回的按钮。
import clsx from "clsx";
import { Bell, RotateCcw, TriangleAlert, Undo2 } from "lucide-react";
import { useTranslations } from "next-intl";
import Link from "next/link";

import type { Change, ChangeItem } from "@/api/generated/model";
import { occurrenceHref } from "@/components/calendar/repeat";
import { Button, Spinner, type TagTone } from "@/components/ui";
import { useChanges, type ChangeStep } from "@/stores/changes";

import { LongText, StepNote } from "./parts";

// 状态以后会加新的值：没见过的用一般的样子
export const stateTones: Record<string, TagTone> = { changed: "warn" };

// 那一条的页面；彻底没有内容的、没见过的种类没有
function pageOf(item: ChangeItem): string | null {
  if (item.occurrence) return occurrenceHref(item.occurrence);
  if (item.expense) return `/expenses/${item.expense.expense_id}`;
  if (item.todo) return `/todos/${item.todo.todo_id}`;
  if (item.watch_id) return `/me/watches/${item.watch_id}`;
  if (item.fixed_cost_id) return `/expenses/fixed/${item.fixed_cost_id}`;
  return item.note ? "/me/memory" : null;
}

// 同一次改动在别处撤销了，卡片跟着变：给最近一次读到的
export const useLatestChange = (given: Change): Change => useChanges((state) => state.known[given.change_id]?.change) ?? given;

// 动到的那一条：叫什么（还在的才能点进去：删掉的、撤销了的，那一页打不开）、什么时候、什么时候提醒
export function ChangedItem({ change }: { change: Change }) {
  const t = useTranslations("changes");
  const { item } = change;
  if (!item) return null;
  const present = change.state === "current" || change.state === "changed";
  const href = change.action !== "deleted" && present ? pageOf(item) : null;
  return (
    <div className={clsx("item", !present && "gone")}>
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
  );
}

// 和哪些日程撞了
export function ChangeConflicts({ change }: { change: Change }) {
  if (!change.conflicts?.length) return null;
  return (
    <div className="conflicts">
      <TriangleAlert size={16} className="mt-0.5 shrink-0" aria-hidden />
      <div className="grow">
        {change.conflicts_note}
        {change.conflicts.map((conflict) => (
          <div key={`${conflict.event_id}:${conflict.start}`}>{conflict.text}</div>
        ))}
      </div>
    </div>
  );
}

// 撤销、找回：能不能点照接口给的。words 是按钮上的字，name 是给读屏念的（几条在一起时说清是哪一条）
export function ChangeSteps({ change, words, name, until = true }: { change: Change; words: Record<ChangeStep, string>; name?: string; until?: boolean }) {
  const id = change.change_id;
  const acting = useChanges((state) => state.acting[id]);
  const { step } = useChanges.getState();
  const { undo } = change;
  if (!undo?.available && !undo?.redo_available) return null;
  const button = (which: ChangeStep) => (
    <Button small icon={acting === which ? undefined : which === "undo" ? Undo2 : RotateCcw} disabled={!!acting} onClick={() => void step(id, which)} label={name && `${words[which]}：${name}`}>
      {acting === which && <Spinner />}
      {words[which]}
    </Button>
  );
  return (
    <div className="card-acts">
      {undo.available && button("undo")}
      {undo.redo_available && button("redo")}
      {until && undo.until_note && <span className="cap">{undo.until_note}</span>}
    </div>
  );
}

// 撤不了的为什么、刚才点了没做成的说明
export function ChangeStepNotes({ change }: { change: Change }) {
  const id = change.change_id;
  const trouble = useChanges((state) => state.troubles[id]);
  const { undo } = change;
  return (
    <>
      {undo?.reason && undo.reason !== change.state_note && <div className="cap">{undo.reason}</div>}
      <StepNote trouble={trouble} said={[undo?.reason, change.state_note]} onRecheck={() => void useChanges.getState().recheck(id)} />
    </>
  );
}
