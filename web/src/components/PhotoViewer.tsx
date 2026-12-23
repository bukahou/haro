"use client";

// 看大图：盖住整个屏幕，一次一张，左右翻（手指滑、按钮、方向键），能放大看细处（长小票的字）；点空的地方、Esc、关闭按钮都能关。
// 用法：openPhotos(几张图, 从第几张看起)。外壳里放一个 <PhotoHost />。
import clsx from "clsx";
import { ChevronLeft, ChevronRight, X, ZoomIn, ZoomOut } from "lucide-react";
import { useTranslations } from "next-intl";
import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { create } from "zustand";

import { BlobImage } from "./BlobImage";
import { stayInside, useReturnFocus } from "./overlay";

export interface Photo {
  key: string;
  alt: string;
  load: () => Promise<Blob>; // 要是稳定的函数（同一张图一直是同一个）
}

const usePhotos = create<{ photos: Photo[]; at: number }>(() => ({ photos: [], at: 0 }));

export const openPhotos = (photos: Photo[], at: number) => usePhotos.setState({ photos, at });
const closePhotos = () => usePhotos.setState({ photos: [], at: 0 });

function Viewer({ photos, first }: { photos: Photo[]; first: number }) {
  const t = useTranslations("photos");
  const [at, setAt] = useState(first);
  const [zoomed, setZoomed] = useState(false);
  const box = useRef<HTMLDivElement>(null);
  const strip = useRef<HTMLDivElement>(null);
  const heading = useRef<number | null>(null); // 按钮、方向键正在翻过去的那一张：滚到之前经过的不算
  useReturnFocus(box);
  useLayoutEffect(() => {
    const element = strip.current;
    if (element) element.scrollLeft = first * element.clientWidth;
  }, [first]);
  const go = (to: number) => {
    const element = strip.current;
    if (!element || to < 0 || to >= photos.length) return;
    const still = window.matchMedia("(prefers-reduced-motion: reduce)").matches;
    setZoomed(false);
    setAt(to);
    heading.current = to;
    element.scrollTo({ left: to * element.clientWidth, behavior: still ? "auto" : "smooth" });
  };
  useEffect(() => {
    const onKey = (event: KeyboardEvent) => event.key === "Escape" && closePhotos();
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);
  return (
    <div
      className={clsx("viewer", zoomed && "zoomed")}
      role="dialog"
      aria-modal="true"
      aria-label={t("title")}
      ref={box}
      tabIndex={-1}
      onKeyDown={(event) => {
        if (event.key === "ArrowLeft" && !zoomed) go(at - 1);
        else if (event.key === "ArrowRight" && !zoomed) go(at + 1);
        else stayInside(event);
      }}
    >
      <div
        className="slides"
        ref={strip}
        onScroll={(event) => {
          const { scrollLeft, clientWidth } = event.currentTarget;
          if (!clientWidth) return;
          const now = Math.round(scrollLeft / clientWidth);
          if (heading.current === null) setAt(now); // 手指滑过去的
          else if (heading.current === now) heading.current = null;
        }}
        onPointerDown={() => void (heading.current = null)}
      >
        {photos.map((photo, index) => (
          <div
            key={photo.key}
            className="slide"
            inert={index !== at}
            onClick={(event) => {
              if ((event.target as HTMLElement).tagName !== "IMG") closePhotos();
              else if (event.detail > 0) setZoomed(!zoomed);
            }}
          >
            <BlobImage load={photo.load} alt={photo.alt} className="photo" />
          </div>
        ))}
      </div>
      <div className="viewer-bar">
        <span role="status" className="num">
          {photos.length > 1 && t("place", { at: at + 1, count: photos.length })}
        </span>
        <span className="hstack">
          <button type="button" onClick={() => setZoomed(!zoomed)} aria-pressed={zoomed} aria-label={t(zoomed ? "fit" : "zoom")} title={t(zoomed ? "fit" : "zoom")}>
            {zoomed ? <ZoomOut size={22} /> : <ZoomIn size={22} />}
          </button>
          <button type="button" onClick={closePhotos} aria-label={t("close")} title={t("close")}>
            <X size={24} />
          </button>
        </span>
      </div>
      {photos.length > 1 && (
        <>
          <button type="button" className="turn prev" aria-disabled={at === 0} onClick={() => go(at - 1)} aria-label={t("previous")} title={t("previous")}>
            <ChevronLeft size={26} />
          </button>
          <button type="button" className="turn next" aria-disabled={at === photos.length - 1} onClick={() => go(at + 1)} aria-label={t("next")} title={t("next")}>
            <ChevronRight size={26} />
          </button>
        </>
      )}
    </div>
  );
}

export function PhotoHost() {
  const { photos, at } = usePhotos();
  return photos.length > 0 ? <Viewer key={photos.map((photo) => photo.key).join()} photos={photos} first={at} /> : null;
}
