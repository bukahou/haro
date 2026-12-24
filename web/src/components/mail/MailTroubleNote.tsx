"use client";

// 点了以后没顺利做完：为什么没做成；没收到回答的写明还不知道，正在自己去看，也能马上看一次。
import { useTranslations } from "next-intl";

import type { Mail } from "@/api/generated/model";
import { Button } from "@/components/ui";
import { useMails } from "@/stores/mails";

export function MailTroubleNote({ mail }: { mail: Mail }) {
  const t = useTranslations("mails.trouble");
  const trouble = useMails((state) => state.troubles[mail.mail_id]);
  if (!trouble) return null;
  return (
    <div className="step-note" role="alert">
      <span>{trouble.kind === "problem" ? trouble.message : t(`${trouble.kind}.${trouble.step === "send" || trouble.step === "edit" ? trouble.step : "other"}`)}</span>
      {trouble.kind === "unsure" && (
        <Button small kind="plain" onClick={() => useMails.getState().recheck(mail.mail_id)}>
          {t("recheck")}
        </Button>
      )}
    </div>
  );
}
