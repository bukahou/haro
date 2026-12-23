"use client";

// 主人这一句带的几张图：一张一格、按顺序，每格是方的（竖着拍、横着拍的混着也整齐），点开看大图。
import clsx from "clsx";
import { useTranslations } from "next-intl";
import { useMemo } from "react";

import { BlobImage } from "@/components/BlobImage";
import { openPhotos, type Photo } from "@/components/PhotoViewer";
import { Spinner } from "@/components/ui";
import { usePictures, type Picture } from "@/stores/pictures";

import { attachmentLoader } from "./attachmentPhotos";

function Grid({ photos, over }: { photos: Photo[]; over?: (index: number) => React.ReactNode }) {
  const t = useTranslations("photos");
  if (!photos.length) return null;
  return (
    <div className={clsx("me-pics", `n${Math.min(photos.length, 5)}`)} role="group" aria-label={t("sent", { count: photos.length })}>
      {photos.map((photo, index) => (
        <div key={photo.key} className="cell">
          <BlobImage load={photo.load} alt="" className="fill" />
          <button type="button" className="open-photo" onClick={() => openPhotos(photos, index)} aria-label={t("open", { name: photo.alt })} />
          {over?.(index)}
        </div>
      ))}
    </div>
  );
}

// 记录里的
export function SentPictures({ ids }: { ids: string[] }) {
  const t = useTranslations("photos");
  const photos = useMemo(() => ids.map((id, index): Photo => ({ key: id, alt: t("nth", { n: index + 1, count: ids.length }), load: attachmentLoader(id) })), [ids, t]);
  return <Grid photos={photos} />;
}

// 传了几成：在传的写百分之几，传完了在等服务端收的转圈；还没轮到的只是暗着
export function UploadMark({ picture }: { picture: Picture }) {
  if (picture.attachmentId || picture.trouble) return null;
  const { part } = picture;
  return <span className="upload-mark">{part !== null && (part < 1 ? <span className="num">{Math.floor(part * 100)}%</span> : <Spinner />)}</span>;
}

const localLoaders = new WeakMap<File, () => Promise<Blob>>();
export function localLoader(file: File): () => Promise<Blob> {
  const loader = localLoaders.get(file) ?? (() => Promise.resolve(file));
  localLoaders.set(file, loader);
  return loader;
}

// 正在发的这一句里的：图还在本机，没传完的写着传了多少
export function SendingPictures({ keys }: { keys: string[] }) {
  const t = useTranslations("photos");
  const known = usePictures((state) => state.known);
  const pictures = keys.flatMap((key) => known[key] ?? []);
  const photos = pictures.map((picture, index): Photo => ({ key: picture.key, alt: t("nth", { n: index + 1, count: pictures.length }), load: localLoader(picture.file) }));
  return <Grid photos={photos} over={(index) => <UploadMark picture={pictures[index]} />} />;
}
