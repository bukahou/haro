"use client";

// 输入框上面、还没发出去的几份文件：正在传的写传了多少、能不传了；传好的写名字、几页（几字）、这一句要用的那一档大约多少钱、文字文件的开头；
// 不收的写服务端说的原因。
import { FileText, RotateCcw, X } from "lucide-react";
import { useTranslations } from "next-intl";
import { useRef } from "react";

import type { AnswerTier } from "@/api/generated/model";
import { Bar, Button, Spinner } from "@/components/ui";
import { useFiles, type PickedFile } from "@/stores/files";
import { knownTier } from "@/stores/tiers";

const none: string[] = [];

// 这一排里的文件，按顺序
export function useFileTray(tray: string): PickedFile[] {
  const keys = useFiles((state) => state.trays[tray]) ?? none;
  const known = useFiles((state) => state.known);
  return keys.flatMap((key) => known[key] ?? []);
}

export function FileTray({ tray, tier, onEmptied }: { tray: string; tier: AnswerTier; onEmptied: () => void }) {
  const files = useFileTray(tray);
  const list = useRef<HTMLUListElement>(null);
  const { remove, retry } = useFiles.getState();
  if (!files.length) return null;
  // 用键盘去掉一份以后，焦点到旁边那份上；最后一份也没了就回输入框
  const drop = (index: number, byKeyboard: boolean) => {
    remove(tray, files[index].key);
    if (files.length === 1) onEmptied();
    else if (byKeyboard) requestAnimationFrame(() => list.current?.querySelectorAll<HTMLElement>(".x")[Math.min(index, files.length - 2)]?.focus());
  };
  return <FileList ref={list} files={files} tier={tier} onDrop={drop} onRetry={retry} />;
}

export function FileList({ files, tier, onDrop, onRetry, ref }: { files: PickedFile[]; tier: AnswerTier; onDrop: (index: number, byKeyboard: boolean) => void; onRetry: (key: string) => void; ref?: React.Ref<HTMLUListElement> }) {
  const t = useTranslations("files");
  const ready = files.filter((file) => file.uploaded).length;
  const failed = files.filter((file) => file.trouble !== null).length;
  const progress = ready + failed < files.length ? t("sending", { ready, count: files.length }) : failed ? t("someFailed") : t("ready");
  return (
    <div className="tray">
      <ul ref={ref} className="files">
        {files.map(({ key, file, uploaded, part, trouble, refused }, index) => {
          const name = uploaded?.name ?? file.name;
          const cost = uploaded?.cost_notes.find((note) => note.tier === knownTier(tier))?.label;
          return (
            <li key={key} className={trouble === null ? undefined : "failed"}>
              <FileText size={20} className="mut mt-0.5 shrink-0" aria-hidden />
              <div className="grow">
                <div className="name">{name}</div>
                {uploaded && (
                  <>
                    <div className="b">{uploaded.size_label}</div>
                    {cost && <div>{cost}</div>}
                    {uploaded.history_note && <div>{uploaded.history_note}</div>}
                    {uploaded.preview && <div className="excerpt mut">{t("preview", { text: uploaded.preview })}</div>}
                  </>
                )}
                {!uploaded && trouble === null && (part !== null && part < 1 ? <Uploading name={name} part={part} /> : <Waiting text={t(part === null ? "queued" : "counting")} />)}
                {trouble !== null && (
                  <p className="dng" role="alert">
                    {trouble}
                  </p>
                )}
                {trouble !== null && !refused && (
                  <Button small icon={RotateCcw} onClick={() => onRetry(key)} label={t("retryNamed", { name })}>
                    {t("retry")}
                  </Button>
                )}
              </div>
              <button type="button" className="icon-btn mut x" onClick={(event) => onDrop(index, event.detail === 0)} aria-label={t(uploaded || trouble !== null ? "remove" : "cancel", { name })} title={t(uploaded || trouble !== null ? "remove" : "cancel", { name })}>
                <X size={18} aria-hidden />
              </button>
            </li>
          );
        })}
      </ul>
      <p className="cap" role="status">
        {progress}
      </p>
    </div>
  );
}

function Uploading({ name, part }: { name: string; part: number }) {
  const t = useTranslations("files");
  const percent = Math.floor(part * 100);
  return (
    <div className="hstack" role="progressbar" aria-label={t("uploading", { name })} aria-valuenow={percent} aria-valuemin={0} aria-valuemax={100}>
      <span className="grow">
        <Bar ratio={part} />
      </span>
      <span className="num">{percent}%</span>
    </div>
  );
}

function Waiting({ text }: { text: string }) {
  return (
    <div className="hstack mut">
      <Spinner />
      {text}
    </div>
  );
}
