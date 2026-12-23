"use client";

// 一笔的几张图（按顺序）：每张一个缩略图，标着第几张，点开看大图；能往前、往后挪，能去掉，能再加一张（到上限为止，上限来自 client-config）。
// 交一笔之前（还在本机的图）、草稿、账目都用它；改了以后怎么办（重新读、只是存）由用它的那一页决定。
import { ChevronLeft, ChevronRight, ImagePlus, X } from "lucide-react";
import { useTranslations } from "next-intl";

import { BlobImage } from "@/components/BlobImage";
import { openPhotos } from "@/components/PhotoViewer";
import { PictureInput } from "@/components/PictureInput";
import { useClientConfig } from "@/stores/clientConfig";

function StripItem({
  id,
  index,
  count,
  loader,
  busy,
  canRemove,
  onOpen,
  onMove,
  onRemove,
}: {
  id: string;
  index: number;
  count: number;
  loader: () => Promise<Blob>;
  busy: boolean;
  canRemove: boolean;
  onOpen: () => void;
  onMove?: (from: number, to: number) => void;
  onRemove?: (id: string) => void;
}) {
  const t = useTranslations("expenses.images");
  return (
    <figure className="m-0">
      <div className="receipt-img">
        <BlobImage load={loader} alt="" className="fill" />
        <button type="button" className="open-photo" onClick={onOpen} aria-label={t("open", { name: t("alt", { n: index + 1, count }) })} />
      </div>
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

// 每张图一个取图的函数；同一张一直是同一个，调顺序时不重新取
const loaders = new WeakMap<(id: string) => Promise<Blob>, Map<string, () => Promise<Blob>>>();
function loaderOf(load: (id: string) => Promise<Blob>, id: string): () => Promise<Blob> {
  const held = loaders.get(load) ?? new Map<string, () => Promise<Blob>>();
  loaders.set(load, held);
  const loader = held.get(id) ?? (() => load(id));
  held.set(id, loader);
  return loader;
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
  addOne = false,
}: {
  ids: string[];
  load: (id: string) => Promise<Blob>; // 要是稳定的函数（useCallback 或模块里的函数）：每张图按编号取
  busy?: boolean;
  minCount?: number; // 至少留几张（草稿至少一张；账目可以一张都没有）
  onMove?: (from: number, to: number) => void;
  onRemove?: (id: string) => void;
  onAdd?: (files: File[]) => void;
  addOne?: boolean; // 一次只加一张（草稿、账目：每加一张是一次请求）
  grid?: boolean; // 横着排成格子（交一笔之前选图时）；不然竖着一张接一张（长小票接着看）
}) {
  const t = useTranslations("expenses.images");
  const max = useClientConfig((state) => state.config?.limits.receipt_max_images ?? 0);
  const open = (at: number) => openPhotos(ids.map((id, index) => ({ key: id, alt: t("alt", { n: index + 1, count: ids.length }), load: loaderOf(load, id) })), at);
  return (
    <div className={grid ? "image-grid" : "stack"} style={grid ? undefined : { gap: 12 }}>
      {ids.map((id, index) => (
        <StripItem key={id} id={id} index={index} count={ids.length} loader={loaderOf(load, id)} busy={busy} canRemove={ids.length > minCount} onOpen={() => open(index)} onMove={onMove} onRemove={onRemove} />
      ))}
      {onAdd && ids.length < max && (
        <PictureInput onPick={onAdd} single={addOne} disabled={busy} label={t("add", { left: max - ids.length })} className="btn sm plain">
          <ImagePlus size={16} aria-hidden />
          {t("add", { left: max - ids.length })}
        </PictureInput>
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
