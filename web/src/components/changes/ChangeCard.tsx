"use client";

// 一次改动的卡片（对话里、「最近的改动」里是同一张）：加了、改了、删了什么，旧的 → 新的，什么时候提醒，和哪些撞了，现在怎样；
// 能撤销的给按钮，撤不了的写原因。写的都是服务端给的字；同一次改动在别处撤销了，这里跟着变（stores/changes.ts）。
import { Bell, CalendarDays, Eye, History, ListTodo, Receipt, Repeat, Sparkles, type LucideIcon } from "lucide-react";
import { useTranslations } from "next-intl";

import type { Change } from "@/api/generated/model";
import { Ico, Tag } from "@/components/ui";

import { ChangeConflicts, ChangedItem, ChangeStepNotes, ChangeSteps, stateTones, useLatestChange } from "./changeParts";
import { FieldChanges } from "./parts";

// 种类以后会加新的值：没见过的用一般的样子
const kindIcons: Record<string, LucideIcon> = { event: CalendarDays, reminder: Bell, expense: Receipt, memory: Sparkles, todo: ListTodo, watch: Eye, fixed_cost: Repeat };

export function ChangeCard({ change: given, time }: { change: Change; time?: string }) {
  const t = useTranslations("changes.step");
  const change = useLatestChange(given);
  const deletion = change.action === "deleted";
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
          <ChangedItem change={change} />
          <FieldChanges fields={change.fields ?? []} />
          <ChangeConflicts change={change} />
          {/* 删除的「撤销」就是把东西找回来，「找回撤销了的删除」就是再删掉它：按钮上写做了会怎样 */}
          <ChangeSteps change={change} words={deletion ? { undo: t("undoDelete"), redo: t("redoDelete") } : { undo: t("undo"), redo: t("redo") }} />
          <ChangeStepNotes change={change} />
        </div>
      </div>
    </div>
  );
}
