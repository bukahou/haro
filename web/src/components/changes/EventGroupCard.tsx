"use client";

// 连着记的几条日程，一张卡片（一张学校通知、演出海报）：列出每一条，不要哪条就去掉哪条，去掉了的还列着、能找回。
import { CalendarDays } from "lucide-react";
import { useTranslations } from "next-intl";

import type { Change, EventGroup } from "@/api/generated/model";
import { Ico, Tag } from "@/components/ui";
import { useChanges } from "@/stores/changes";

import { ChangeConflicts, ChangedItem, ChangeStepNotes, ChangeSteps, stateTones, useLatestChange } from "./changeParts";
import { FieldChanges } from "./parts";

function GroupedEvent({ given }: { given: Change }) {
  const t = useTranslations("changes.group");
  const change = useLatestChange(given);
  return (
    <li>
      <div className="between items-start">
        <div className="grow stack" style={{ gap: 4 }}>
          <ChangedItem change={change} />
          {change.state_note && (
            <div>
              <Tag tone={stateTones[change.state] ?? "neutral"}>{change.state_note}</Tag>
            </div>
          )}
        </div>
        <ChangeSteps change={change} words={{ undo: t("drop"), redo: t("keep") }} name={change.item?.label ?? change.title} until={false} />
      </div>
      <FieldChanges fields={change.fields ?? []} />
      <ChangeConflicts change={change} />
      <ChangeStepNotes change={change} />
    </li>
  );
}

export function EventGroupCard({ group }: { group: EventGroup }) {
  const { title, note, items } = group;
  const known = useChanges((state) => state.known);
  const stale = items.some((item) => (known[item.change_id]?.change ?? item).state !== item.state); // 刚去掉、找回了一条：那一句说的还是之前的，等重新读到再写
  const until = [...new Set(items.map((item) => (known[item.change_id]?.change ?? item).undo).flatMap((undo) => (undo?.available && undo.until_note) || []))];
  return (
    <div className="res-card change-card event-group">
      <div className="hstack">
        <Ico icon={CalendarDays} />
        <div className="grow">
          <div className="b">{title}</div>
          {note && !stale && <div className="group-note">{note}</div>}
        </div>
      </div>
      <ul>
        {items.map((item) => (
          <GroupedEvent key={item.change_id} given={item} />
        ))}
      </ul>
      {until.map((line) => (
        <div key={line} className="cap">
          {line}
        </div>
      ))}
    </div>
  );
}
