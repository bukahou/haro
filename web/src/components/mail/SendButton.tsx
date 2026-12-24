"use client";

// 「发给谁」的按钮：发出去收不回来，所以刚出现、刚换了一版的一小会儿里点了不算（连点两下「再来一次」「保存」，第二下不会落在这里），
// 按住回车不放也不算。
import { Send } from "lucide-react";
import { useTranslations } from "next-intl";
import { useEffect, useRef } from "react";

import type { Mail } from "@/api/generated/model";

const settleMillis = 700;

// 发给谁：写完整的地址，不写名字（名字能写成谁都行）
export function useSendingTo() {
  const t = useTranslations("mails");
  return (mail: Mail) => {
    const everyone = [...mail.to, ...mail.cc];
    const address = everyone[0]?.address ?? "";
    return everyone.length > 1 ? t("toMany", { address, count: everyone.length }) : address;
  };
}

export function SendButton({ mail, onSend }: { mail: Mail; onSend: () => void }) {
  const t = useTranslations("mails");
  const sendingTo = useSendingTo();
  const shownAt = useRef(Infinity);
  useEffect(() => {
    shownAt.current = performance.now();
  }, []);
  return (
    <button
      type="button"
      className="btn sm solid mail-send"
      onKeyDown={(event) => event.repeat && event.preventDefault()}
      onClick={() => performance.now() - shownAt.current >= settleMillis && onSend()}
    >
      <Send size={16} aria-hidden />
      <span>{t("send", { to: sendingTo(mail) })}</span>
    </button>
  );
}
