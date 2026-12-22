"use client";

// 输入框：文字、要发的一张图片、发送（正在答时是停止）。
import { ArrowUp, ImageIcon, Square, X } from "lucide-react";
import { useTranslations } from "next-intl";
import { useEffect, useMemo, useRef, useState } from "react";

import { showToast } from "@/components/overlay";
import { isPlainEnter } from "@/lib/enterKey";
import { useClientConfig } from "@/stores/clientConfig";

export function Composer({ busy, onSend, onStop, placeholder }: { busy: boolean; onSend: (text: string, image: File | null) => void; onStop: () => void; placeholder: string }) {
  const t = useTranslations("chat");
  const maxBytes = useClientConfig((state) => state.config?.limits.attachment_max_bytes);
  const [text, setText] = useState("");
  const [image, setImage] = useState<File | null>(null);
  const preview = useMemo(() => (image ? URL.createObjectURL(image) : null), [image]);
  const box = useRef<HTMLTextAreaElement>(null);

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
    element.style.height = "auto";
    element.style.height = `${Math.min(element.scrollHeight, 160)}px`;
    element.style.overflowY = element.scrollHeight > 160 ? "auto" : "hidden"; // 到了最高才出滚动条
  };
  const submit = () => {
    const value = text.trim();
    if (busy || !value) return; // 契约：一句必须有文字（图片是附在这句上的）
    onSend(value, image);
    setText("");
    setImage(null);
    requestAnimationFrame(grow);
  };

  return (
    <div className="composer">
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
          <button type="button" className="round solid" onClick={submit} disabled={!text.trim()} aria-label={t("send")} title={t("send")}>
            <ArrowUp size={20} />
          </button>
        )}
      </div>
    </div>
  );
}
