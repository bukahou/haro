"use client";

// 没发出去、放回输入框的那一句上面的说明：为什么没发出去（服务端写好的）、能换成日常再发。要不要换由主人点，⛔ 不自己换。
import { AlertTriangle } from "lucide-react";
import { useTranslations } from "next-intl";

import { Banner, Button } from "@/components/ui";
import type { ReturnedMessage } from "@/stores/chat";
import { canAskDaily, choiceOf, useTiers } from "@/stores/tiers";

import type { ResendChoice, TierChange } from "./Composer";

export function ReturnedNote({ returned, resend, disabled, onResend, onDismiss }: { returned: ReturnedMessage; resend: ResendChoice; disabled: boolean; onResend: (change: TierChange) => void; onDismiss: () => void }) {
  const t = useTranslations("chat");
  const daily = useTiers((state) => choiceOf(state.choices, "daily")?.label) ?? t("tier.usual");
  const offers = canAskDaily(returned.code) ? { once: resend !== "keep", keep: resend !== "once" } : { once: false, keep: false };
  return (
    <div className="returned" role="alert">
      <Banner tone="danger" icon={AlertTriangle}>
        <div className="b">{t("notSent")}</div>
        <div>{returned.message}</div>
        <div className="mt-2 flex flex-wrap gap-2">
          {offers.once && (
            <Button small disabled={disabled} onClick={() => onResend({ tier: "daily", keep: false })}>
              {t(offers.keep ? "tier.resendOnce" : "tier.resend", { tier: daily })}
            </Button>
          )}
          {offers.keep && (
            <Button small disabled={disabled} onClick={() => onResend({ tier: "daily", keep: true })}>
              {t("tier.resendKeep", { tier: daily })}
            </Button>
          )}
          <Button small kind="plain" onClick={onDismiss}>
            {t("dismiss")}
          </Button>
        </div>
      </Banner>
    </div>
  );
}
