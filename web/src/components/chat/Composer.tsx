"use client";

// 输入框：文字（快到上限时写还能写几个字）、要发的一张图片、接着哪个调查问、只有这一句用哪一档、发送（正在答时是停止）。
// 没发出去交回来的那一句（选的那一档不给用）放回输入框，上面写着原因和能换成什么再发。
import { ArrowUp, FlaskConical, ImageIcon, Square, X } from "lucide-react";
import { useTranslations } from "next-intl";
import { useEffect, useMemo, useRef, useState } from "react";

import { showToast } from "@/components/overlay";
import { charsLeft } from "@/lib/charsLeft";
import { isPlainEnter } from "@/lib/enterKey";
import type { AnswerTier } from "@/api/generated/model";
import type { ReturnedMessage } from "@/stores/chat";
import { useClientConfig } from "@/stores/clientConfig";

import { ReturnedNote } from "./ReturnedNote";
import { NextTierNote } from "./TierPicker";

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
  busy,
  onSend,
  onStop,
  placeholder,
  following = null,
  onUnfollow,
  nextTier = null,
  onClearNextTier = () => undefined,
  returned = null,
  onDismissReturned = () => undefined,
  resend = "once",
}: {
  busy: boolean;
  onSend: (text: string, image: File | null, change?: TierChange) => void;
  onStop: () => void;
  placeholder: string;
  following?: string | null; // 接着哪个调查问（它的问题）
  onUnfollow?: () => void;
  nextTier?: AnswerTier | null; // 只有下一句用哪一档
  onClearNextTier?: () => void;
  returned?: ReturnedMessage | null; // 没发出去、交回来的那一句
  onDismissReturned?: () => void;
  resend?: ResendChoice;
}) {
  const t = useTranslations("chat");
  const maxBytes = useClientConfig((state) => state.config?.limits.attachment_max_bytes);
  const [text, setText] = useState("");
  const [image, setImage] = useState<File | null>(null);
  const preview = useMemo(() => (image ? URL.createObjectURL(image) : null), [image]);
  const box = useRef<HTMLTextAreaElement>(null);
  const maxChars = useClientConfig((state) => state.config?.limits.message_max_chars);
  const [taken, setTaken] = useState<ReturnedMessage | null>(null); // 已经放回输入框的那一句
  if (returned !== taken) {
    setTaken(returned);
    if (returned) {
      setText((typed) => [returned.text, typed].filter((part) => part.trim()).join("\n")); // 这一会儿又打了字的，接在后面
      setImage((picked) => picked ?? returned.image);
    }
  }
  const left = useMemo(() => charsLeft(text.trim(), maxChars), [text, maxChars]);
  const tooLong = left !== null && left < 0;

  useEffect(() => {
    if (following !== null) box.current?.focus(); // 点了「接着问」：接着打字就行
  }, [following]);

  useEffect(() => () => void (preview && URL.revokeObjectURL(preview)), [preview]);

  const pick = (file: File | null | undefined) => {
    if (!file) return;
    if (maxBytes && file.size > maxBytes) {
      showToast(t("imageTooLarge", { mb: Math.floor(maxBytes / 1024 / 1024) }));
      return;
    }
    setImage(file);
  };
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
  const sendable = !busy && !!text.trim() && !tooLong; // 契约：一句必须有文字（图片是附在这句上的）
  const submit = (change?: TierChange) => {
    if (!sendable) return;
    onSend(text.trim(), image, change);
    setText("");
    setImage(null);
    requestAnimationFrame(grow);
  };

  return (
    <div className="composer">
      {returned && <ReturnedNote returned={returned} resend={resend} disabled={!sendable} onResend={submit} onDismiss={onDismissReturned} />}
      {nextTier && <NextTierNote tier={nextTier} onClear={onClearNextTier} />}
      {following !== null && (
        <div className="following">
          <FlaskConical size={16} aria-hidden />
          <span className="ell grow">{t("following", { question: following })}</span>
          <button type="button" className="icon-btn mut" onClick={onUnfollow} aria-label={t("unfollow")} title={t("unfollow")}>
            <X size={16} />
          </button>
        </div>
      )}
      {image && preview && (
        <div className="attach-preview">
          <div className="thumb">
            {/* eslint-disable-next-line @next/next/no-img-element -- 本机选的图片（blob: 地址），不经 next/image */}
            <img src={preview} alt={t("pendingImage")} />
            <button type="button" className="x" onClick={() => setImage(null)} aria-label={t("removeImage")}>
              <X size={12} />
            </button>
          </div>
          <span className="cap">{t("imageHint")}</span>
        </div>
      )}
      <div className="composer-inner">
        <label className="round cursor-pointer" title={t("addImage")} aria-label={t("addImage")}>
          <ImageIcon size={20} />
          <input
            type="file"
            accept="image/jpeg,image/png,image/webp"
            hidden
            onChange={(event) => {
              pick(event.target.files?.[0]);
              event.target.value = "";
            }}
          />
        </label>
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
            const file = [...event.clipboardData.files].find((item) => item.type.startsWith("image/"));
            if (file) {
              event.preventDefault();
              pick(file);
            }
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
