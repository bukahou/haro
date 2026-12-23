"use client";

// 要带令牌取的图片（对话里的、小票和账目的原图）：快看到时才取，先取成 Blob 再给 <img>，离开时释放。没取到的点一下再试。
import clsx from "clsx";
import { ImageIcon, ImageOff } from "lucide-react";
import { useTranslations } from "next-intl";
import { useEffect, useRef, useState } from "react";

export function BlobImage({ load, alt, className, hidden }: { load: () => Promise<Blob>; alt: string; className?: string; hidden?: boolean }) {
  const t = useTranslations("photos");
  const [url, setURL] = useState<string | null>(null);
  const [failed, setFailed] = useState(false);
  const [near, setNear] = useState(false); // 快看到了
  const box = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!box.current || typeof IntersectionObserver === "undefined") return setNear(true);
    const observer = new IntersectionObserver((entries) => entries.some((entry) => entry.isIntersecting) && setNear(true), { rootMargin: "600px" });
    observer.observe(box.current);
    return () => observer.disconnect();
  }, []);
  useEffect(() => {
    if (!near || failed) return;
    let alive = true;
    let made: string | null = null;
    load().then(
      (blob) => {
        if (!alive) return;
        made = URL.createObjectURL(blob);
        setURL(made);
      },
      () => alive && setFailed(true),
    );
    return () => {
      alive = false;
      if (made) URL.revokeObjectURL(made);
    };
  }, [load, near, failed]);
  return (
    <div className={clsx(className, "blob-image")} ref={box} aria-hidden={hidden}>
      {url && !failed ? (
        // eslint-disable-next-line @next/next/no-img-element -- 带令牌取回的图片（blob: 地址），不经 next/image
        <img src={url} alt={alt} draggable={false} />
      ) : failed ? (
        <button type="button" className="reload" onClick={() => setFailed(false)} aria-label={t("reload", { name: alt })}>
          <ImageOff size={24} aria-hidden />
        </button>
      ) : (
        <ImageIcon size={28} aria-hidden />
      )}
    </div>
  );
}
