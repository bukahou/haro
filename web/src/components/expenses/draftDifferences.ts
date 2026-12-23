// 同一张小票两次读出的草稿差在哪：只给主人看的几项（旧的 → 新的），一样的不列。
import type { Receipt } from "@/api/generated/model";

export interface Difference {
  label: string;
  before: string | null;
  after: string | null;
}

export interface DifferenceWords {
  merchant: string;
  spent: string;
  total: string;
  items: string;
  images: string;
  time: (iso: string) => string;
  itemsCount: (count: number) => string;
  imagesCount: (count: number) => string;
}

export function draftDifferences(before: Receipt, after: Receipt, words: DifferenceWords): Difference[] {
  const row = (label: string, of: (receipt: Receipt) => string | null | undefined): Difference => ({ label, before: of(before) || null, after: of(after) || null });
  return [
    row(words.images, (receipt) => words.imagesCount(receipt.images.length)),
    row(words.merchant, ({ draft }) => draft?.merchant),
    row(words.spent, ({ draft }) => draft?.spent_at && words.time(draft.spent_at)),
    row(words.total, ({ draft }) => draft?.total && `${draft.total} ${draft.currency}`.trim()),
    row(words.items, ({ draft }) => draft && words.itemsCount(draft.items.length)),
  ].filter((difference) => difference.before !== difference.after);
}
