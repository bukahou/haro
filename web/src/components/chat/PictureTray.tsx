"use client";

// 输入框上面、还没发出去的几张图：传了多少、没传成的为什么（能重试）；能删，能往前往后挪（haro 按这个顺序看），点开看大图。
import { ChevronLeft, ChevronRight, RotateCcw, X } from "lucide-react";
import { useTranslations } from "next-intl";
import { useRef } from "react";

import { BlobImage } from "@/components/BlobImage";
import { openPhotos, type Photo } from "@/components/PhotoViewer";
import { showToast } from "@/components/overlay";
import { useClientConfig } from "@/stores/clientConfig";
import { usePictures, type Picture } from "@/stores/pictures";

import { localLoader, UploadMark } from "./Pictures";

const none: string[] = [];

// 这一排里的图，按顺序
export function useTray(tray: string): Picture[] {
  const keys = usePictures((state) => state.trays[tray]) ?? none;
  const known = usePictures((state) => state.known);
  return keys.flatMap((key) => known[key] ?? []);
}

// 选、拍、拖、贴进来的都走这里：放得下的加进去，放不下的说一声
export function usePick(tray: string) {
  const t = useTranslations("photos");
  const limits = useClientConfig((state) => state.config?.limits);
  return (files: File[]) => {
    const { tooMany, tooLarge } = usePictures.getState().pick(tray, files);
    if (tooLarge && limits) showToast(t("tooLarge", { mb: Math.floor(limits.attachment_max_bytes / 1024 / 1024) }));
    else if (tooMany) showToast(t("tooMany", { max: limits?.message_max_attachments ?? 1 }));
  };
}

export function PictureTray({ tray, onEmptied }: { tray: string; onEmptied: () => void }) {
  const t = useTranslations("photos");
  const pictures = useTray(tray);
  const row = useRef<HTMLUListElement>(null);
  const { remove, move, retry } = usePictures.getState();
  if (!pictures.length) return null;
  const nth = (index: number) => t("nth", { n: index + 1, count: pictures.length });
  const photos = pictures.map((picture, index): Photo => ({ key: picture.key, alt: nth(index), load: localLoader(picture.file) }));
  const sent = pictures.filter((picture) => picture.attachmentId).length;
  const failed = pictures.filter((picture) => picture.trouble !== null).length;
  const waiting = pictures.some((picture) => picture.conversationId === null);
  const progress = waiting ? t("onSend") : sent + failed < pictures.length ? t("sending", { sent, count: pictures.length }) : failed ? t("someFailed") : t("ready");
  // 用键盘去掉一张以后，焦点到旁边那张上；最后一张也没了就回输入框
  const drop = (index: number, byKeyboard: boolean) => {
    remove(tray, pictures[index].key);
    if (pictures.length === 1) onEmptied();
    else if (byKeyboard) requestAnimationFrame(() => row.current?.querySelectorAll<HTMLElement>(".x")[Math.min(index, pictures.length - 2)]?.focus());
  };
  return (
    <div className="tray">
      <ul ref={row}>
        {pictures.map((picture, index) => (
          <li key={picture.key}>
            <div className={picture.trouble === null ? "cell" : "cell failed"}>
              <BlobImage load={localLoader(picture.file)} alt="" className="fill" />
              <button type="button" className="open-photo" onClick={() => openPhotos(photos, index)} aria-label={t("open", { name: nth(index) })} />
              <UploadMark picture={picture} />
              {picture.trouble !== null && (
                <button type="button" className="again" onClick={() => retry(picture.key)} aria-label={t("retryNth", { name: nth(index) })} title={t("retry")}>
                  <RotateCcw size={20} aria-hidden />
                </button>
              )}
              <button type="button" className="x" onClick={(event) => drop(index, event.detail === 0)} aria-label={t("remove", { name: nth(index) })} title={t("remove", { name: nth(index) })}>
                <span>
                  <X size={14} aria-hidden />
                </span>
              </button>
            </div>
            {pictures.length > 1 && (
              <div className="order">
                <button type="button" aria-disabled={index === 0} onClick={() => move(tray, index, index - 1)} aria-label={t("earlier", { name: nth(index) })} title={t("earlier", { name: nth(index) })}>
                  <ChevronLeft size={18} aria-hidden />
                </button>
                <span className="num" aria-hidden>
                  {index + 1}
                </span>
                <button type="button" aria-disabled={index === pictures.length - 1} onClick={() => move(tray, index, index + 1)} aria-label={t("later", { name: nth(index) })} title={t("later", { name: nth(index) })}>
                  <ChevronRight size={18} aria-hidden />
                </button>
              </div>
            )}
          </li>
        ))}
      </ul>
      {pictures.map(
        (picture, index) =>
          picture.trouble !== null && (
            <p key={picture.key} className="dng" role="alert">
              {t("trouble", { name: nth(index), why: picture.trouble })}
            </p>
          ),
      )}
      <p className="cap" role="status">
        {progress}
      </p>
    </div>
  );
}
