"use client";

// 主人这一句带的几份文件：名字、几页，点了取回来（下载）。⛔ 不在网页里打开：文件是别人写的，里面可能藏着网页代码。
import { Download, FileText } from "lucide-react";
import { useTranslations } from "next-intl";
import { useState } from "react";

import { getFile } from "@/api/generated/conversations/conversations";
import type { SentFile } from "@/api/generated/model";
import { problemMessage, problemOf } from "@/api/problem";
import { Spinner } from "@/components/ui";
import { saveFile } from "@/lib/saveFile";
import { useFiles } from "@/stores/files";

function SentFileRow({ file }: { file: SentFile }) {
  const t = useTranslations("files");
  const [busy, setBusy] = useState(false);
  const [trouble, setTrouble] = useState<string | null>(null);
  const fetchBack = async () => {
    if (busy) return; // 不用 disabled：点着的按钮一禁用，焦点就丢了
    setBusy(true);
    setTrouble(null);
    try {
      saveFile(await getFile(file.file_id), file.name);
    } catch (failure) {
      setTrouble(problemOf(failure)?.code === "not_found" ? t("gone") : t("notFetched", { why: problemMessage(failure) }));
    }
    setBusy(false);
  };
  return (
    <li>
      <button type="button" className="me-file" onClick={() => void fetchBack()} aria-busy={busy} aria-label={t("fetch", { name: file.name })} title={t("fetch", { name: file.name })}>
        <FileText size={18} className="shrink-0" aria-hidden />
        <span className="grow">
          <span className="name">{file.name}</span>
          <span className="cap block">{file.size_label}</span>
        </span>
        {busy ? <Spinner /> : <Download size={16} className="mut shrink-0" aria-hidden />}
      </button>
      {trouble && (
        <p className="cap dng" role="alert">
          {trouble}
        </p>
      )}
    </li>
  );
}

// 记录里的
export function SentFiles({ files }: { files: SentFile[] | undefined }) {
  const t = useTranslations("files");
  if (!files?.length) return null;
  return (
    <ul className="me-files" aria-label={t("sent", { count: files.length })}>
      {files.map((file) => (
        <SentFileRow key={file.file_id} file={file} />
      ))}
    </ul>
  );
}

// 正在发的这一句里的
export function SendingFiles({ keys }: { keys: string[] }) {
  const t = useTranslations("files");
  const known = useFiles((state) => state.known);
  const files = keys.flatMap((key) => known[key] ?? []);
  if (!files.length) return null;
  return (
    <ul className="me-files" aria-label={t("sent", { count: files.length })}>
      {files.map((file) => (
        <li key={file.key}>
          <div className="me-file">
            <FileText size={18} className="shrink-0" aria-hidden />
            <span className="grow">
              <span className="name">{file.uploaded?.name ?? file.file.name}</span>
              <span className="cap block">{file.uploaded?.size_label ?? t("queued")}</span>
            </span>
          </div>
        </li>
      ))}
    </ul>
  );
}
