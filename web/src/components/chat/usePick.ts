"use client";

// 选、拍、拖、贴进来的都走这里：图片进图片那一排，别的进文件那一排；放得下的加进去，放不下、太大的当场说一声。
import { useTranslations } from "next-intl";

import { isImage } from "@/components/PictureInput";
import { showToast } from "@/components/overlay";
import { useClientConfig } from "@/stores/clientConfig";
import { useFiles, useTakesFiles } from "@/stores/files";
import { usePictures } from "@/stores/pictures";

const megabytes = (bytes: number) => Math.floor(bytes / 1024 / 1024);

export function usePick(tray: string) {
  const t = useTranslations();
  const limits = useClientConfig((state) => state.config?.limits);
  const takesFiles = useTakesFiles();
  return (picked: File[]) => {
    const images = picked.filter(isImage);
    const files = picked.filter((file) => !isImage(file));
    const said: string[] = [];
    if (images.length) {
      const { tooMany, tooLarge } = usePictures.getState().pick(tray, images);
      if (tooLarge && limits) said.push(t("photos.tooLarge", { mb: megabytes(limits.attachment_max_bytes) }));
      if (tooMany) said.push(t("photos.tooMany", { max: limits?.message_max_attachments ?? 1 }));
    }
    if (files.length && !takesFiles) said.push(t("photos.notImages"));
    else if (files.length) {
      const { tooMany, tooLarge } = useFiles.getState().pick(tray, files);
      if (tooLarge) said.push(t("files.tooLarge", { mb: megabytes(limits?.file_max_bytes ?? 0) }));
      if (tooMany) said.push(t("files.tooMany", { max: limits?.message_max_files ?? 0 }));
    }
    if (said.length) showToast(said.join("；"));
  };
}
