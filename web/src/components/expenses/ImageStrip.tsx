"use client";

// 一笔的几张图（按顺序）：每张一个缩略图，标着第几张；能往前、往后挪，能去掉，能再加一张（到上限为止，上限来自 client-config）。
// 交一笔之前（还在本机的图）、草稿、账目都用它；改了以后怎么办（重新读、只是存）由用它的那一页决定。
import { ChevronLeft, ChevronRight, ImagePlus, X } from "lucide-react";
import { useTranslations } from "next-intl";
import { useCallback } from "react";

import { BlobImage } from "@/components/BlobImage";
import { useClientConfig } from "@/stores/clientConfig";

export const imageTypes = "image/jpeg,image/png,image/webp";

function StripItem({
  id,
  index,
  count,
  load,
  busy,
  canRemove,
  onMove,
  onRemove,
}: {
  id: string;
  index: number;
  count: number;
  load: (id: string) => Promise<Blob>;
  busy: boolean;
  canRemove: boolean;
  onMove?: (from: number, to: number) => void;
  onRemove?: (id: string) => void;
}) {
  const t = useTranslations("expenses.images");
  const loadThis = useCallback(() => load(id), [load, id]);
  return (
    <figure className="m-0">
      <BlobImage load={loadThis} alt={t("alt", { n: index + 1, count })} className="receipt-img" />
      <figcaption className="between mt-1">
        <span className="cap num">{t("position", { n: index + 1, count })}</span>
        <span className="hstack" style={{ gap: 2 }}>
          {onMove && count > 1 && (
            <>
              <button type="button" className="icon-btn mut" disabled={busy || index === 0} onClick={() => onMove(index, index - 1)} aria-label={t("earlier")}>
                <ChevronLeft size={16} />
              </button>
              <button type="button" className="icon-btn mut" disabled={busy || index === count - 1} onClick={() => onMove(index, index + 1)} aria-label={t("later")}>
                <ChevronRight size={16} />
              </button>
            </>
          )}
          {onRemove && (
            <button type="button" className="icon-btn mut" disabled={busy || !canRemove} onClick={() => onRemove(id)} aria-label={t("remove")}>
              <X size={16} />
            </button>
          )}
        </span>
      </figcaption>
    </figure>
  );
}

export function ImageStrip({
  ids,
  load,
  busy = false,
  minCount = 0,
  onMove,
  onRemove,
  onAdd,
  grid = false,
}: {
  ids: string[];
  load: (id: string) => Promise<Blob>; // 要是稳定的函数（useCallback 或模块里的函数）：每张图按编号取
  busy?: boolean;
  minCount?: number; // 至少留几张（草稿至少一张；账目可以一张都没有）
  onMove?: (from: number, to: number) => void;
  onRemove?: (id: string) => void;
  onAdd?: (file: File) => void;
  grid?: boolean; // 横着排成格子（交一笔之前选图时）；不然竖着一张接一张（长小票接着看）
}) {
  const t = useTranslations("expenses.images");
  const max = useClientConfig((state) => state.config?.limits.receipt_max_images ?? 0);
  return (
    <div className={grid ? "image-grid" : "stack"} style={grid ? undefined : { gap: 12 }}>
      {ids.map((id, index) => (
        <StripItem key={id} id={id} index={index} count={ids.length} load={load} busy={busy} canRemove={ids.length > minCount} onMove={onMove} onRemove={onRemove} />
      ))}
      {onAdd && ids.length < max && (
        <label className={busy ? "btn sm plain opacity-50" : "btn sm plain"}>
          <ImagePlus size={16} aria-hidden />
          {t("add", { left: max - ids.length })}
          <input
            type="file"
            accept={imageTypes}
            hidden
            disabled={busy}
            onChange={(event) => {
              const file = event.target.files?.[0];
              event.target.value = ""; // 同一张再选一次也算
              if (file) onAdd(file);
            }}
          />
        </label>
      )}
    </div>
  );
}

// moved 是把第 from 张挪到第 to 张以后的顺序（不改原来的）。
export function moved<T>(list: T[], from: number, to: number): T[] {
  const next = [...list];
  const [item] = next.splice(from, 1);
  next.splice(to, 0, item);
  return next;
}
