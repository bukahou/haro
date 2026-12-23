// 盯着的表单里填的东西 ↔ 接口：新建交全部，改只交改了的几项（契约 WatchPatch）。能选哪几种、多久一次、多久到期都是服务端给的（WatchOptions）。
import type { Watch, WatchInput, WatchKindOption, WatchMail, WatchPatch, WatchWeather } from "@/api/generated/model";
import type { FieldProblems } from "@/api/problem";
import type { DayKey } from "@/lib/calendarDays";

export interface ConditionDraft {
  metric: string;
  compare: string;
  number: string;
}

export interface WatchDraft {
  kind: string;
  what: string;
  url: string;
  search: string;
  mail: Record<keyof WatchMail, string[]>; // 一样里可以写几个，至少留一格
  weather: { place: string; from: DayKey; to: DayKey; everyDay: boolean; conditions: ConditionDraft[] };
  everyHours: number | null; // null = 没动过：新建照这一种的默认，改的不变
  days: number | null; // 同上；天气的默认是盯到那几天过完
  tellNow: boolean;
  once: boolean | null; // 等到了就停；null = 没选过：新建的由 haro 按他的话判断，改的不变
}

export const mailFields = ["from", "subject", "words"] as const satisfies readonly (keyof WatchMail)[];
export const metrics = ["rain_chance", "rain_mm", "high", "low"] as const;
export const compares = ["below", "at_most", "at_least", "above"] as const;

export const emptyCondition: ConditionDraft = { metric: "rain_chance", compare: "at_most", number: "" };

export const emptyWatch = (kind: string, from: DayKey, to: DayKey): WatchDraft => ({
  kind, what: "", url: "", search: "", mail: { from: [""], subject: [""], words: [""] },
  weather: { place: "", from, to, everyDay: false, conditions: [emptyCondition] }, everyHours: null, days: null, tellNow: false, once: null,
});

export function draftOfWatch(watch: Watch, today: DayKey): WatchDraft {
  const { weather, mail } = watch;
  const listed = (values: string[] | undefined) => (values?.length ? values : [""]);
  return {
    ...emptyWatch(watch.kind, today, today), what: watch.what, url: watch.url ?? "", search: watch.topic?.search ?? "", tellNow: watch.tell_now, once: watch.once,
    mail: { from: listed(mail?.from), subject: listed(mail?.subject), words: listed(mail?.words) },
    ...(weather && {
      weather: {
        place: weather.place ?? "", from: weather.from, to: weather.to, everyDay: weather.match === "all",
        conditions: weather.conditions.map((condition) => ({ metric: condition.metric, compare: condition.compare, number: String(condition.number) })),
      },
    }),
  };
}

// 没填网址开头的 https:// 的补上：手机上抄网址常常不带
const addressOf = (url: string) => (url.includes("://") || !url ? url : `https://${url}`);

const filled = (values: string[]) => values.map((value) => value.trim()).filter(Boolean);

function mailOf(draft: WatchDraft): WatchMail {
  return Object.fromEntries(mailFields.flatMap((field) => (filled(draft.mail[field]).length ? [[field, filled(draft.mail[field])]] : [])));
}

function weatherOf({ weather }: WatchDraft): WatchWeather {
  return {
    place: weather.place.trim() || null, from: weather.from, to: weather.to, match: weather.everyDay ? "all" : "any",
    conditions: weather.conditions.map((condition) => ({ metric: condition.metric, compare: condition.compare, number: Number(condition.number) })),
  };
}

type Target = Pick<WatchInput, "page" | "topic" | "weather" | "mail">;

function targetOf(draft: WatchDraft): Target {
  switch (draft.kind) {
    case "page":
      return { page: { url: addressOf(draft.url.trim()) } };
    case "topic":
      return { topic: { search: draft.search.trim() } };
    case "weather":
      return { weather: weatherOf(draft) };
    case "mail":
      return { mail: mailOf(draft) };
  }
  return {};
}

// missingOf 是还没填的是哪几项（和服务端指出来的写法一样）：填了才去看，不白等
export function missingOf(draft: WatchDraft): string[] {
  const missing = draft.what.trim() ? [] : ["/what"];
  switch (draft.kind) {
    case "page":
      return draft.url.trim() ? missing : ["/page/url", ...missing];
    case "topic":
      return draft.search.trim() ? missing : ["/topic/search", ...missing];
    case "weather":
      return [...missing, ...draft.weather.conditions.flatMap(({ number }, index) => (number.trim() && Number.isFinite(Number(number)) ? [] : [`/weather/conditions/${index}/number`]))];
    case "mail":
      return Object.keys(mailOf(draft)).length ? missing : [...missing, "/mail"];
  }
  return missing;
}

export const everyOf = (draft: WatchDraft, kind: WatchKindOption | undefined) => Math.max(draft.everyHours ?? kind?.default_every_hours ?? 0, kind?.min_every_hours ?? 0);

export function watchInputOf(draft: WatchDraft, kind: WatchKindOption | undefined): WatchInput {
  return {
    what: draft.what.trim(), ...targetOf(draft), tell_now: draft.tellNow, ...(draft.once !== null && { once: draft.once }),
    ...(draft.everyHours !== null && { every_hours: everyOf(draft, kind) }), ...(draft.days !== null && { days: draft.days }),
  };
}

// watchPatchOf 是要交的那几项；什么都没改是 null。original 是打开表单时的样子
export function watchPatchOf(original: WatchDraft, draft: WatchDraft): WatchPatch | null {
  const target = targetOf(draft);
  const patch: WatchPatch = {
    ...(draft.what.trim() !== original.what && { what: draft.what.trim() }),
    ...(JSON.stringify(target) !== JSON.stringify(targetOf(original)) && target),
    ...(draft.everyHours !== null && { every_hours: draft.everyHours }),
    ...(draft.days !== null && { days: draft.days }),
    ...(draft.tellNow !== original.tellNow && { tell_now: draft.tellNow }),
    ...(draft.once !== null && draft.once !== original.once && { once: draft.once }),
  };
  return Object.keys(patch).length ? patch : null;
}

// 改了这几项，服务端要当场再看一次（契约 updateWatch）：要等，等的时候写明在做什么
export const looksAgain = (kind: string, patch: WatchPatch): boolean => !!(patch.page || patch.topic || patch.weather || patch.mail || (patch.what && kind !== "weather"));

// problemUnder 是标在这一项和它里面的说明（/mail/from 连同 /mail/from/1）；exact 只要正好标在它上面的
export function problemUnder(problems: FieldProblems, pointer: string, exact = false): string | null {
  const found = Object.entries(problems).filter(([at]) => at === pointer || (!exact && at.startsWith(`${pointer}/`)));
  return found.length ? [...new Set(found.map(([, detail]) => detail))].join("；") : null;
}

// 表单里有地方标的几项；别的（以后加的）和整体的说明写在一起
const placed = ["/what", "/page", "/topic", "/weather", "/mail", "/every_hours", "/days", "/tell_now", "/once"];
export const unplacedProblems = (problems: FieldProblems): string[] =>
  Object.entries(problems).flatMap(([at, detail]) => (placed.some((pointer) => at === pointer || at.startsWith(`${pointer}/`)) ? [] : [detail]));
