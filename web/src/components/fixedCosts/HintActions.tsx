"use client";

// 「这几个月都在同一家花了同样的钱，要不要当固定支出」：要（照规律加一条，在「固定支出」里能再改）、不要（这家店这个金额不再问）。答了几处一起不见。
import { useTranslations } from "next-intl";

import { showToast } from "@/components/overlay";
import { Button, Spinner } from "@/components/ui";
import { useFixedCosts } from "@/stores/fixedCosts";

export function HintActions({ hintId }: { hintId: string }) {
  const t = useTranslations("fixedCosts.hint");
  const acting = useFixedCosts((state) => state.acting[hintId] ?? false);
  const answer = async (accept: boolean) => {
    const outcome = await useFixedCosts.getState().answerHint(hintId, accept);
    if (outcome.message !== undefined) return void (outcome.message && showToast(outcome.message));
    showToast(accept ? [t("added"), outcome.fixedCost?.next_label].filter(Boolean).join("，") : t("dismissed"));
  };
  return (
    <div className="card-acts">
      <Button small disabled={acting} onClick={() => void answer(true)}>
        {acting && <Spinner />}
        {t("accept")}
      </Button>
      <Button small kind="plain" disabled={acting} onClick={() => void answer(false)}>
        {t("dismiss")}
      </Button>
    </div>
  );
}
