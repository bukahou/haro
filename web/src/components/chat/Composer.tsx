"use client";

// 输入框：文字（快到上限时写还能写几个字）、要发的几张图片（PictureTray）和几份文件（FileTray）（可以只发这些）、带着哪一条问、只有这一句用哪一档、发送（正在答时是停止）。
// 没发出去交回来的那一句放回输入框，上面写着原因；选的那一档不给用的，还写着能换成什么再发。
import { ArrowUp, Camera, ImageIcon, Paperclip, Square } from "lucide-react";
import { useTranslations } from "next-intl";
import { useEffect, useMemo, useRef, useState } from "react";

import { DocumentInput, PictureInput } from "@/components/PictureInput";
import { charsLeft } from "@/lib/charsLeft";
import { isPlainEnter } from "@/lib/enterKey";
import type { AnswerTier, TurnAbout } from "@/api/generated/model";
import type { ReturnedMessage } from "@/stores/chat";
import { useClientConfig } from "@/stores/clientConfig";
import { useTakesFiles } from "@/stores/files";

import type { AboutName } from "./about";
import { AboutNote } from "./AboutTag";
import { FileTray, useFileTray } from "./FileTray";
import { PictureTray, useTray } from "./PictureTray";
import { ReturnedNote } from "./ReturnedNote";
import { NextTierNote } from "./TierPicker";
import { usePick } from "./usePick";

// 输入框最高多少；这么多字以后一定到了最高，不用再量（量一次要把整段字排一遍，粘贴几万字时会卡）
const tallestPixels = 160;
const surelyTallestChars = 2000;

// 交回来的那一句换一档再发：换成哪一档；keep = 这条对话以后都用它，不只是这一句
export interface TierChange {
  tier: AnswerTier;
  keep: boolean;
}

// 能怎么换着再发：只换这一句、只能连这条对话一起换（对话还没建成）、两样都给
export type ResendChoice = "once" | "keep" | "both";

export function Composer({
  tray,
  busy,
  onSend,
  onStop,
  placeholder,
  about = null,
  aboutName = { state: "unread" },
  onDropAbout = () => undefined,
  tier,
  nextTier = null,
  onClearNextTier = () => undefined,
  returned = null,
  onDismissReturned = () => undefined,
  resend = "once",
}: {
  tray: string; // 图片、文件放在哪一排（usePictures、useFiles）
  busy: boolean;
  onSend: (text: string, change?: TierChange) => void;
  onStop: () => void;
  placeholder: string;
  about?: TurnAbout | null; // 带着哪一条问
  aboutName?: AboutName; // 它叫什么
  onDropAbout?: () => void;
  tier: AnswerTier; // 这条对话用哪一档
  nextTier?: AnswerTier | null; // 只有下一句用哪一档
  onClearNextTier?: () => void;
  returned?: ReturnedMessage | null; // 没发出去、交回来的那一句
  onDismissReturned?: () => void;
  resend?: ResendChoice;
}) {
  const t = useTranslations("chat");
  const [text, setText] = useState("");
  const pictures = useTray(tray);
  const files = useFileTray(tray);
  const takesFiles = useTakesFiles();
  const pick = usePick(tray);
  const box = useRef<HTMLTextAreaElement>(null);
  const maxChars = useClientConfig((state) => state.config?.limits.message_max_chars);
  const [taken, setTaken] = useState<ReturnedMessage | null>(null); // 已经放回输入框的那一句
  if (returned !== taken) {
    setTaken(returned);
    if (returned) setText((typed) => [returned.text, typed].filter((part) => part.trim()).join("\n")); // 这一会儿又打了字的，接在后面
  }
  const left = useMemo(() => charsLeft(text.trim(), maxChars), [text, maxChars]);
  const tooLong = left !== null && left < 0;

  const carried = about && `${about.kind}/${about.id}`;
  useEffect(() => {
    if (carried !== null) box.current?.focus(); // 点了「问 haro」「接着问」：接着打字就行
  }, [carried]);

  const grow = () => {
    const element = box.current;
    if (!element) return;
    if (element.value.length > surelyTallestChars) {
      element.style.height = `${tallestPixels}px`;
      element.style.overflowY = "auto";
      return;
    }
    element.style.height = "auto";
    element.style.height = `${Math.min(element.scrollHeight, tallestPixels)}px`;
    element.style.overflowY = element.scrollHeight > tallestPixels ? "auto" : "hidden"; // 到了最高才出滚动条
  };
  useEffect(() => {
    if (!returned) return;
    grow();
    box.current?.focus();
  }, [returned]);
  // 可以只发图、只发文件。在传的图不用等，发出去以后接着传；文件要等传好，看得到几页、大约多少钱。没传成的先重试或者去掉
  const sendable = !busy && (!!text.trim() || pictures.length > 0 || files.length > 0) && !tooLong && pictures.every((picture) => picture.trouble === null) && files.every((file) => file.uploaded);
  const submit = (change?: TierChange) => {
    if (!sendable) return;
    onSend(text.trim(), change);
    setText("");
    requestAnimationFrame(grow);
  };

  return (
    <div className="composer">
      {returned?.message && <ReturnedNote returned={returned} resend={resend} disabled={!sendable} onResend={submit} onDismiss={onDismissReturned} />}
      {nextTier && <NextTierNote tier={nextTier} onClear={onClearNextTier} />}
      {about && <AboutNote about={about} name={aboutName} onDrop={onDropAbout} />}
      <FileTray tray={tray} tier={nextTier ?? tier} onEmptied={() => box.current?.focus()} />
      <PictureTray tray={tray} onEmptied={() => box.current?.focus()} />
      <div className="composer-inner">
        <PictureInput onPick={pick} label={t("addImage")} className="round">
          <ImageIcon size={20} />
        </PictureInput>
        {takesFiles && (
          <DocumentInput onPick={pick} label={t("addFile")} className="round">
            <Paperclip size={20} />
          </DocumentInput>
        )}
        {!text && (
          <PictureInput shoot onPick={pick} label={t("shoot")} className="round">
            <Camera size={20} />
          </PictureInput>
        )}
        <textarea
          ref={box}
          rows={1}
          value={text}
          placeholder={placeholder}
          aria-label={placeholder}
          onChange={(event) => {
            setText(event.target.value);
            grow();
          }}
          onPaste={(event) => {
            const pasted = [...event.clipboardData.files];
            if (!pasted.length) return;
            event.preventDefault();
            pick(pasted);
          }}
          onKeyDown={(event) => {
            if (isPlainEnter(event) && !event.shiftKey) {
              event.preventDefault();
              submit();
            }
          }}
        />
        {busy ? (
          <button type="button" className="round solid" onClick={onStop} aria-label={t("stop")} title={t("stop")}>
            <Square size={16} fill="currentColor" />
          </button>
        ) : (
          <button type="button" className="round solid" onClick={() => submit()} disabled={!sendable} aria-label={t("send")} title={t("send")}>
            <ArrowUp size={20} />
          </button>
        )}
      </div>
      {left !== null && (
        <p className={tooLong ? "chars-left dng" : "chars-left"} role="status">
          {tooLong ? t("charsOver", { count: -left }) : t("charsLeft", { count: left })}
        </p>
      )}
    </div>
  );
}
