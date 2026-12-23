"use client";

// 盯天气要填的：哪里、哪几天、什么样的天气（几个条件，同一天都要满足）、有一天就算还是每天都要。
import clsx from "clsx";
import { Plus, X } from "lucide-react";
import { useTranslations } from "next-intl";
import Link from "next/link";

import type { FieldProblems } from "@/api/problem";
import { Button, Field, FieldError, IconButton } from "@/components/ui";

import { compares, emptyCondition, metrics, problemUnder, type ConditionDraft, type WatchDraft } from "./draft";

type Weather = WatchDraft["weather"];

export function WeatherFields({ weather, problems, onChange }: { weather: Weather; problems: FieldProblems; onChange: (change: Partial<Weather>) => void }) {
  const t = useTranslations("watches.form.weather");
  const name = (group: "metrics" | "compares", value: string) => (t.has(`${group}.${value}`) ? t(`${group}.${value}`) : value); // 以后加的照原样
  const placeProblem = problemUnder(problems, "/weather/place");
  const setCondition = (index: number, change: Partial<ConditionDraft>) => onChange({ conditions: weather.conditions.map((condition, at) => (at === index ? { ...condition, ...change } : condition)) });
  return (
    <>
      <Field
        label={t("place")}
        error={placeProblem}
        note={
          placeProblem && !weather.place.trim() ? (
            <Link href="/me/home" className="acc underline">
              {t("setHome")}
            </Link>
          ) : undefined
        }
      >
        <input className="input" value={weather.place} placeholder={t("placePlaceholder")} onChange={(event) => onChange({ place: event.target.value })} />
      </Field>
      <div className="two-fields">
        <Field label={t("from")} error={problemUnder(problems, "/weather/from")}>
          <input
            className="input"
            type="date"
            value={weather.from}
            onChange={(event) => event.target.value && onChange({ from: event.target.value, to: event.target.value > weather.to ? event.target.value : weather.to })}
          />
        </Field>
        <Field label={t("to")} error={problemUnder(problems, "/weather/to")}>
          <input className="input" type="date" value={weather.to} min={weather.from} onChange={(event) => event.target.value && onChange({ to: event.target.value })} />
        </Field>
      </div>
      <fieldset className={clsx("field conditions-field", problemUnder(problems, "/weather/conditions") && "invalid")}>
        <legend>{t("conditions")}</legend>
        {weather.conditions.map((condition, index) => (
          <div key={index} className="weather-condition">
            <select className="input" value={condition.metric} aria-label={t("metric")} onChange={(event) => setCondition(index, { metric: event.target.value })}>
              {[...new Set([...metrics, condition.metric])].map((metric) => (
                <option key={metric} value={metric}>
                  {name("metrics", metric)}
                </option>
              ))}
            </select>
            <select className="input" value={condition.compare} aria-label={t("compare")} onChange={(event) => setCondition(index, { compare: event.target.value })}>
              {[...new Set([...compares, condition.compare])].map((compare) => (
                <option key={compare} value={compare}>
                  {name("compares", compare)}
                </option>
              ))}
            </select>
            <span className="hstack">
              <input
                className="input"
                type="number"
                step="any"
                value={condition.number}
                aria-label={t("number")}
                aria-invalid={!!problemUnder(problems, `/weather/conditions/${index}`)}
                onChange={(event) => setCondition(index, { number: event.target.value })}
              />
              <span className="sub shrink-0">{t.has(`units.${condition.metric}`) && t(`units.${condition.metric}`)}</span>
              {weather.conditions.length > 1 && (
                <IconButton icon={X} label={t("removeCondition", { number: index + 1 })} muted size={18} onClick={() => onChange({ conditions: weather.conditions.filter((_, at) => at !== index) })} />
              )}
            </span>
          </div>
        ))}
        <div>
          <Button small kind="plain" icon={Plus} onClick={() => onChange({ conditions: [...weather.conditions, emptyCondition] })}>
            {t("addCondition")}
          </Button>
        </div>
        <FieldError message={problemUnder(problems, "/weather/conditions")} />
      </fieldset>
      <fieldset className="field route-choice">
        <legend>{t("match")}</legend>
        <div className="wrap">
          {[false, true].map((everyDay) => (
            <label key={String(everyDay)} className={clsx("chip", weather.everyDay === everyDay && "on")}>
              <input type="radio" name="weather-match" checked={weather.everyDay === everyDay} onChange={() => onChange({ everyDay })} />
              {t(everyDay ? "matchAll" : "matchAny")}
            </label>
          ))}
        </div>
      </fieldset>
      <FieldError message={problemUnder(problems, "/weather", true)} />
    </>
  );
}
