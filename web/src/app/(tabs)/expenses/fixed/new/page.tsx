"use client";

// 加一条固定支出：币种先填账号的默认货币，日子先填家里今天。加好了去看那一条（写着下一次哪天）。
import { useTranslations } from "next-intl";
import { useRouter } from "next/navigation";
import { useState } from "react";

import type { FixedCostList } from "@/api/generated/model";
import type { FieldProblems } from "@/api/problem";
import { getMe } from "@/api/generated/me/me";
import { emptyFixedCost, fixedCostInputOf } from "@/components/fixedCosts/draft";
import { FixedCostForm } from "@/components/fixedCosts/FixedCostForm";
import { useFixedCostList } from "@/components/fixedCosts/useFixedCostList";
import { showToast } from "@/components/overlay";
import { useHomeToday } from "@/components/todos/useHomeToday";
import { Failure, Loading, Page } from "@/components/ui";
import { useApi } from "@/lib/useApi";
import { useFixedCosts } from "@/stores/fixedCosts";

const loadMe = () => getMe();

function NewFixedCost({ currency, repeats }: { currency: string; repeats: FixedCostList["repeats"] }) {
  const t = useTranslations("fixedCosts");
  const router = useRouter();
  const today = useHomeToday();
  const busy = useFixedCosts((state) => state.acting.new ?? false);
  const [trouble, setTrouble] = useState<{ message: string; problems: FieldProblems } | null>(null);
  return (
    <FixedCostForm
      initial={emptyFixedCost(currency, today, repeats[0]?.rrule ?? "")}
      repeats={repeats}
      busy={busy}
      problems={trouble?.problems ?? {}}
      message={trouble?.message ?? null}
      cancelHref="/expenses/fixed"
      onSave={async (draft) => {
        setTrouble(null);
        const outcome = await useFixedCosts.getState().create(fixedCostInputOf(draft));
        if (outcome.message !== undefined) return setTrouble(outcome);
        showToast(t("added"));
        router.replace(`/expenses/fixed/${outcome.fixedCost?.fixed_cost_id}`);
      }}
    />
  );
}

export default function NewFixedCostPage() {
  const t = useTranslations("fixedCosts");
  useFixedCostList();
  const me = useApi(loadMe);
  const list = useFixedCosts((state) => state.list);
  const error = useFixedCosts((state) => state.listError) ?? me.error;
  return (
    <Page title={t("newTitle")} back="/expenses/fixed">
      {me.data && list ? <NewFixedCost currency={me.data.default_currency} repeats={list.repeats} /> : error ? <Failure message={error} /> : <Loading />}
    </Page>
  );
}
