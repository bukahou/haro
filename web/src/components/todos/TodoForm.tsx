"use client";

// 记一件 / 改一件要办的：要办什么、有没有期限（只有日期，或者到几点）、重复、备注。校验交给服务端，指出哪一项不对时说明显示在那一项下面。
// todo 是在改的那一件；办完了的只能改标题和备注。
import { useTranslations } from "next-intl";
import { useState } from "react";

import type { Todo } from "@/api/generated/model";
import type { FieldProblems } from "@/api/problem";
import { isCustomRule, repeatChoices, useRepeatLabel } from "@/components/calendar/repeat";
import { Button, Field, Toggle } from "@/components/ui";
import type { DayKey } from "@/lib/calendarDays";
import { deviceTimeZone } from "@/stores/account";
import { useClientConfig } from "@/stores/clientConfig";

import { missesTime, type TodoDraft } from "./draft";

export function TodoForm({
  initial,
  todo,
  today,
  busy,
  problems = {},
  onSave,
  onCancel,
}: {
  initial: TodoDraft;
  today: DayKey; // 家里的今天：打开「有期限」时先填它
  todo?: Todo;
  busy: boolean;
  problems?: FieldProblems;
  onSave: (draft: TodoDraft) => void;
  onCancel: () => void;
}) {
  const t = useTranslations("todos.form");
  const common = useTranslations("common");
  const repeatLabel = useRepeatLabel();
  const config = useClientConfig((state) => state.config);
  const [draft, setDraft] = useState(initial);
  const [timeMissing, setTimeMissing] = useState(false);
  const set = (change: Partial<TodoDraft>) => setDraft((current) => ({ ...current, ...change }));
  const done = !!todo && todo.done_at !== null;
  const [here, home] = [deviceTimeZone(), config?.todos?.time_zone];
  return (
    <form
      className="card"
      onSubmit={(event) => {
        event.preventDefault();
        setTimeMissing(missesTime(draft));
        if (draft.title.trim() && !missesTime(draft)) onSave(draft);
      }}
    >
      <div className="stack" style={{ gap: 14 }}>
        <Field label={t("title")} error={problems["/title"]}>
          <input
            className="input"
            value={draft.title}
            maxLength={config?.limits.todo_title_max_chars}
            placeholder={t("titlePlaceholder")}
            autoFocus={!todo}
            onChange={(event) => set({ title: event.target.value })}
          />
        </Field>
        {!done && (
          <>
            <div className="between">
              <span>{t("dated")}</span>
              <Toggle on={draft.dated} onChange={(dated) => set({ dated, day: draft.day || today })} label={t("dated")} />
            </div>
            {draft.dated && (
              <>
                <div className="between">
                  <span>{t("timed")}</span>
                  <Toggle on={draft.timed} onChange={(timed) => set({ timed })} label={t("timed")} />
                </div>
                <Field
                  label={t("due")}
                  error={(timeMissing && missesTime(draft) ? t("timeMissing") : null) ?? problems["/due"] ?? problems["/due/date"] ?? problems["/due/at"] ?? problems["/clear_due"]}
                  note={draft.timed && here && home && here !== home ? t("deviceTime", { here, home }) : undefined}
                >
                  <div className="hstack">
                    <input className="input" type="date" value={draft.day} aria-label={t("day")} onChange={(event) => event.target.value && set({ day: event.target.value })} />
                    {draft.timed && <input className="input" type="time" value={draft.time} aria-label={t("time")} onChange={(event) => set({ time: event.target.value })} />}
                  </div>
                </Field>
                <Field
                  label={t("repeat")}
                  error={problems["/rrule"]}
                  note={isCustomRule(draft.rule) && draft.rule === initial.rule && draft.day !== initial.day ? t("keepRuleNote") : undefined}
                >
                  <select className="input" value={draft.rule ?? ""} onChange={(event) => set({ rule: event.target.value || null })}>
                    <option value="">{repeatLabel(null)}</option>
                    {repeatChoices.map((rule) => (
                      <option key={rule} value={rule}>
                        {repeatLabel(rule)}
                      </option>
                    ))}
                    {isCustomRule(initial.rule) && <option value={initial.rule ?? ""}>{t("keepRule", { repeat: todo?.repeat_label ?? repeatLabel(initial.rule) })}</option>}
                  </select>
                </Field>
              </>
            )}
          </>
        )}
        <Field label={t("notes")} error={problems["/notes"]}>
          <textarea
            className="input"
            style={{ minHeight: 80 }}
            value={draft.notes}
            maxLength={config?.limits.todo_notes_max_chars}
            placeholder={t("optional")}
            onChange={(event) => set({ notes: event.target.value })}
          />
        </Field>
      </div>
      <div className="actions">
        <Button kind="solid" type="submit" disabled={busy || !draft.title.trim()}>
          {common("save")}
        </Button>
        <Button kind="plain" onClick={onCancel}>
          {common("cancel")}
        </Button>
      </div>
    </form>
  );
}
