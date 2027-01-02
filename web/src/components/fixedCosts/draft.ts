// 固定支出的表单里填的东西 ↔ 接口：新建交全部，改只交改了的几项（契约 FixedCostPatch）。多久一次能选哪几种是服务端给的；现在的不在里面的（对 haro 说的「每四个月」）
// 原样留着、照服务端写的字显示，没动它就不交。
import type { FixedCost, FixedCostInput, FixedCostList, FixedCostPatch } from "@/api/generated/model";
import type { DayKey } from "@/lib/calendarDays";
import { plainAmount } from "@/lib/plainAmount";

export interface FixedCostDraft {
  name: string;
  varies: boolean; // 每次不一样，到日子问
  amount: string;
  currency: string;
  rrule: string;
  start: DayKey; // 新建：第一次是哪天；改：下一次是哪天（停了的、到头了的是原来从哪天起）
  category: string;
  payment: string;
  note: string;
}

export const emptyFixedCost = (currency: string, today: DayKey, rrule: string): FixedCostDraft => ({
  name: "", varies: false, amount: "", currency, rrule, start: today, category: "", payment: "", note: "",
});

export const draftOfFixedCost = (one: FixedCost): FixedCostDraft => ({
  name: one.name, varies: !one.amount, amount: one.amount?.amount ?? "", currency: one.currency, rrule: one.rrule, start: one.next ?? one.start,
  category: one.category?.key ?? "", payment: one.payment_method ?? "", note: one.note ?? "",
});

type RepeatOption = Pick<FixedCostList["repeats"][number], "rrule" | "label">;

// repeatChoices 是能选的多久一次；current 是在改的那一条现在的，不在能选的里面时排在最前
export function repeatChoices(repeats: RepeatOption[], current?: FixedCost): RepeatOption[] {
  return current && !repeats.some((choice) => choice.rrule === current.rrule) ? [{ rrule: current.rrule, label: current.repeat_label }, ...repeats] : repeats;
}

const code = (draft: FixedCostDraft) => plainAmount(draft.currency).toUpperCase();

// missingOf 是还没填的是哪几项（和服务端指出来的写法一样）：填了才交
export const missingOf = (draft: FixedCostDraft): string[] => [
  ...(draft.name.trim() ? [] : ["/name"]), ...(draft.varies || plainAmount(draft.amount) ? [] : ["/amount"]), ...(draft.start ? [] : ["/start"]),
];

export const fixedCostInputOf = (draft: FixedCostDraft): FixedCostInput => ({
  name: draft.name.trim(), rrule: draft.rrule, start: draft.start,
  ...(draft.varies ? { currency: code(draft) } : { amount: { amount: plainAmount(draft.amount), currency: code(draft) } }),
  ...(draft.category && { category: draft.category }), ...(draft.payment.trim() && { payment_method: draft.payment.trim() }), ...(draft.note.trim() && { note: draft.note.trim() }),
});

// fixedCostPatchOf 是要交的那几项；什么都没改是 null。original 是打开表单时的样子：别的窗口刚改的别的几项不会被盖回去
export function fixedCostPatchOf(original: FixedCostDraft, draft: FixedCostDraft): FixedCostPatch | null {
  const moved = draft.rrule !== original.rrule || draft.start !== original.start;
  const priced = draft.varies !== original.varies || code(draft) !== code(original) || (!draft.varies && plainAmount(draft.amount) !== plainAmount(original.amount));
  const patch: FixedCostPatch = {
    ...(draft.name.trim() !== original.name && { name: draft.name.trim() }),
    ...(draft.rrule !== original.rrule && { rrule: draft.rrule }),
    ...(moved && { start: draft.start }), // 换了多久一次的，也要写从哪天起
    ...(priced && !draft.varies && { amount: { amount: plainAmount(draft.amount), currency: code(draft) } }),
    ...(priced && draft.varies && { ...(!original.varies && { clear_amount: true }), ...(code(draft) !== code(original) && { currency: code(draft) }) }),
    ...(draft.category !== original.category && { category: draft.category }),
    ...(draft.payment.trim() !== original.payment && { payment_method: draft.payment.trim() }),
    ...(draft.note.trim() !== original.note && { note: draft.note.trim() }),
  };
  return Object.keys(patch).length ? patch : null;
}

// 表单里有地方标的几项；别的（以后加的）写在最上面
const placed = ["/name", "/amount", "/currency", "/rrule", "/start", "/category", "/payment_method", "/note"];
export const placeOf = (pointer: string) => placed.find((place) => pointer === place || pointer.startsWith(`${place}/`));
