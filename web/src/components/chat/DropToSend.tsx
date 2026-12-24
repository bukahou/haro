"use client";

// 一条对话的整块地方都能把图片、文件拖进来：拖到上面时写一句，放下就加进输入框上面那一排。
import { ImagePlus } from "lucide-react";
import { useTranslations } from "next-intl";
import { useRef, useState } from "react";

import { showToast } from "@/components/overlay";

import { usePick } from "./usePick";

// 拖进来的里面有没有文件夹：浏览器也当成一份文件给，读不出来
const hasFolder = (data: DataTransfer) => [...data.items].some((item) => item.webkitGetAsEntry?.()?.isDirectory);

export function DropToSend({ tray, children }: { tray: string; children: React.ReactNode }) {
  const t = useTranslations("files");
  const pick = usePick(tray);
  const [over, setOver] = useState(false);
  const depth = useRef(0); // 在里面的元素之间移动时，进、出会一对一对地来
  const leave = () => {
    depth.current = 0;
    setOver(false);
  };
  const files = (event: React.DragEvent) => event.dataTransfer.types.includes("Files");
  return (
    <section
      className="thread"
      onDragEnter={(event) => {
        if (!files(event)) return;
        depth.current++;
        setOver(true);
      }}
      onDragLeave={(event) => {
        if (files(event) && --depth.current <= 0) leave();
      }}
      onDragOver={(event) => files(event) && event.preventDefault()}
      onDrop={(event) => {
        if (!files(event)) return;
        event.preventDefault();
        leave();
        if (hasFolder(event.dataTransfer)) showToast(t("noFolders"));
        else pick([...event.dataTransfer.files]);
      }}
    >
      {children}
      {over && (
        <div className="drop-here" aria-hidden>
          <ImagePlus size={32} />
          {t("dropHere")}
        </div>
      )}
    </section>
  );
}
