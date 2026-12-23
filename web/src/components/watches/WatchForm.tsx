"use client";

// 盯一件 / 改一件：盯哪一种（现在盯不了的灰着，点了写明为什么、去哪弄好）、盯什么、多久看一次、到哪天、等到了停不停、有变化要不要马上告诉他。
// 校验交给服务端（除了还没填的，免得白等），指出哪一项不对时说明显示在那一项下面，焦点移过去。watch 是在改的那一件：种类不能换。
import clsx from "clsx";
import { useTranslations } from "next-intl";
import { useEffect, useRef, useState } from "react";

import type { Watch, WatchOptions } from "@/api/generated/model";
import type { FieldProblems } from "@/api/problem";
import { Button, Failure, Field, FieldError, Spinner, Toggle } from "@/components/ui";

import { everyOf, mailFields, missingOf, problemUnder, unplacedProblems, type WatchDraft } from "./draft";
import { FixNotice } from "./FixNotice";
import { formKinds, iconOfKind } from "./kinds";
import { ValueList } from "./ValueList";
import { WeatherFields } from "./WeatherFields";

// 焦点放到第一处不对的地方；都标不上的放在表单上（最上面写着原因）
const focusProblem = (form: HTMLFormElement | null) =>
  (form?.querySelector<HTMLElement>('[aria-invalid="true"], label.invalid .input, .mail-fields.invalid input') ?? form)?.focus();

interface WatchFormProps {
  initial: WatchDraft;
  options: WatchOptions;
  watch?: Watch;
  busy: boolean;
  problems: FieldProblems; // 上一次交上去没成的：哪一项不对
  message: string | null; // 整体的说明
  onSave: (draft: WatchDraft) => void;
  onCancel: () => void;
}

export function WatchForm({ initial, options, watch, busy, problems, message, onSave, onCancel }: WatchFormProps) {
  const t = useTranslations("watches.form");
  const common = useTranslations("common");
  const [draft, setDraft] = useState(initial);
  const [missing, setMissing] = useState<string[]>([]);
  const box = useRef<HTMLFormElement>(null);
  const set = (change: Partial<WatchDraft>) => setDraft((current) => ({ ...current, ...change }));
  const kinds = options.kinds.filter((kind) => formKinds.includes(kind.kind));
  const kind = options.kinds.find((option) => option.kind === draft.kind);
  const open = !!watch || !!kind?.available; // 在改的照样能改别的几项
  const kindText = formKinds.includes(draft.kind) ? draft.kind : "other";

  // 没填的、服务端说不对的一起标；改过的那一项，等再交一次才重新说
  const stillMissing = missingOf(draft);
  const shown: FieldProblems = { ...problems, ...Object.fromEntries(missing.filter((pointer) => stillMissing.includes(pointer)).map((pointer) => [pointer, t(pointer === "/mail" ? "mailMissing" : "missing")])) };
  const general = [...unplacedProblems(problems), ...(message && !Object.keys(problems).length ? [message] : [])].join("；");
  const failed = Object.keys(problems).length > 0 || !!message;
  useEffect(() => {
    if (failed) focusProblem(box.current);
  }, [failed, problems]);

  const mailProblem = problemUnder(shown, "/mail", true);
  const every = watch && draft.everyHours === null ? watch.every_hours : everyOf(draft, kind);
  const everyChoices = options.every.filter((choice) => choice.every_hours >= (kind?.min_every_hours ?? 0));
  const daysDefault = watch ? t("daysKeep") : draft.kind === "weather" ? t("daysWeather") : null;
  return (
    <form
      ref={box}
      tabIndex={-1}
      className="card outline-none"
      noValidate
      onSubmit={(event) => {
        event.preventDefault();
        setMissing(stillMissing);
        if (!stillMissing.length) return onSave(draft);
        requestAnimationFrame(() => focusProblem(box.current));
      }}
    >
      <div className="stack" style={{ gap: 16 }}>
        {general && <Failure message={general} />}
        {!watch && (
          <fieldset className="field route-choice">
            <legend>{t("kind")}</legend>
            <div className="wrap">
              {kinds.map((option) => {
                const Icon = iconOfKind(option.kind);
                return (
                  <label key={option.kind} className={clsx("chip", option.kind === draft.kind && "on", !option.available && "off")}>
                    <input type="radio" name="watch-kind" value={option.kind} checked={option.kind === draft.kind} onChange={() => set({ kind: option.kind })} />
                    <Icon size={16} aria-hidden />
                    {option.label}
                    {!option.available && <span className="sr-only">{t("closed")}</span>}
                  </label>
                );
              })}
            </div>
          </fieldset>
        )}
        {kind && !kind.available && <FixNotice note={kind.note} screen={kind.fix_screen} />}
        {open && (
          <>
            {draft.kind === "page" && (
              <Field label={t("url")} note={t("urlNote")} error={problemUnder(shown, "/page")}>
                <input
                  className="input"
                  inputMode="url"
                  autoCapitalize="none"
                  autoComplete="off"
                  autoCorrect="off"
                  spellCheck={false}
                  placeholder="https://"
                  value={draft.url}
                  onChange={(event) => set({ url: event.target.value })}
                />
              </Field>
            )}
            {draft.kind === "topic" && (
              <Field label={t("search")} note={t("searchNote")} error={problemUnder(shown, "/topic")}>
                <input className="input" value={draft.search} placeholder={t("searchPlaceholder")} onChange={(event) => set({ search: event.target.value })} />
              </Field>
            )}
            {draft.kind === "mail" && (
              <div className={clsx("stack mail-fields", mailProblem && "invalid")} role="group" aria-label={kind?.label} style={{ gap: 16 }}>
                <p className="sub">{t("mailHint")}</p>
                {mailFields.map((field) => (
                  <ValueList
                    key={field}
                    label={t(`mail.${field}`)}
                    placeholder={t(`mail.${field}Placeholder`)}
                    values={draft.mail[field]}
                    error={problemUnder(shown, `/mail/${field}`)}
                    onChange={(values) => set({ mail: { ...draft.mail, [field]: values } })}
                  />
                ))}
                <FieldError message={mailProblem} />
              </div>
            )}
            {draft.kind === "weather" && <WeatherFields weather={draft.weather} problems={shown} onChange={(change) => set({ weather: { ...draft.weather, ...change } })} />}
            <Field label={t(`what.${kindText}`)} error={problemUnder(shown, "/what")}>
              <textarea className="input" style={{ minHeight: 64 }} value={draft.what} placeholder={t(`whatPlaceholder.${kindText}`)} onChange={(event) => set({ what: event.target.value })} />
            </Field>
            <div className="two-fields">
              <Field label={t("every")} error={problemUnder(shown, "/every_hours")}>
                <select className="input" value={every} onChange={(event) => set({ everyHours: Number(event.target.value) })}>
                  {watch && !everyChoices.some((choice) => choice.every_hours === watch.every_hours) && <option value={watch.every_hours}>{watch.every_label}</option>}
                  {everyChoices.map((choice) => (
                    <option key={choice.every_hours} value={choice.every_hours}>
                      {choice.label}
                    </option>
                  ))}
                </select>
              </Field>
              <Field label={t("days")} note={watch && draft.days === null ? watch.until_label : undefined} error={problemUnder(shown, "/days")}>
                <select className="input" value={draft.days ?? (daysDefault ? "" : options.default_days)} onChange={(event) => set({ days: event.target.value ? Number(event.target.value) : null })}>
                  {daysDefault && <option value="">{daysDefault}</option>}
                  {options.days.map((choice) => (
                    <option key={choice.days} value={choice.days}>
                      {watch ? t("daysFromNow", { days: choice.label }) : choice.label}
                    </option>
                  ))}
                </select>
              </Field>
            </div>
            <Field
              label={t("once")}
              note={draft.kind === "weather" && draft.weather.everyDay && draft.once ? t("onceEveryDay") : undefined}
              error={problemUnder(shown, "/once")}
            >
              <select className="input" value={draft.once === null ? "" : String(draft.once)} onChange={(event) => set({ once: event.target.value ? event.target.value === "true" : null })}>
                {!watch && <option value="">{t("onceAuto")}</option>}
                <option value="true">{t("onceStop")}</option>
                <option value="false">{t("onceKeep")}</option>
              </select>
            </Field>
            <div className="between">
              <span>
                {t("tellNow")}
                <span className="cap block">{t(draft.kind === "mail" ? "tellNowNoteMail" : "tellNowNote")}</span>
              </span>
              <Toggle on={draft.tellNow} onChange={(tellNow) => set({ tellNow })} label={t("tellNow")} />
            </div>
          </>
        )}
      </div>
      <div className="actions">
        {open && (
          <Button kind="solid" type="submit" disabled={busy}>
            {busy && <Spinner />}
            {watch ? common("save") : t("start")}
          </Button>
        )}
        <Button kind="plain" onClick={onCancel}>
          {common("cancel")}
        </Button>
      </div>
    </form>
  );
}
