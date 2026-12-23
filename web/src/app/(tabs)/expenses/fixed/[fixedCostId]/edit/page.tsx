"use client";

// 改一条固定支出：只交改了的几项，只管以后的，记过的账不动。
import { useTranslations } from "next-intl";
import { useParams, useRouter } from "next/navigation";
import { useEffect, useState } from "react";

import type { FixedCost, FixedCostList } from "@/api/generated/model";
import type { FieldProblems } from "@/api/problem";
import { draftOfFixedCost, fixedCostPatchOf } from "@/components/fixedCosts/draft";
import { FixedCostForm } from "@/components/fixedCosts/FixedCostForm";
import { useFixedCostList } from "@/components/fixedCosts/useFixedCostList";
import { showToast } from "@/components/overlay";
import { Failure, Loading, Page } from "@/components/ui";
import { useFixedCosts } from "@/stores/fixedCosts";

function FixedCostEditor({ fixedCost, repeats }: { fixedCost: FixedCost; repeats: FixedCostList["repeats"] }) {
  const common = useTranslations("common");
  const router = useRouter();
  const [opened] = useState(fixedCost); // 打开时的样子：只交和它不一样的几项
  const original = draftOfFixedCost(opened);
  const id = fixedCost.fixed_cost_id;
  const busy = useFixedCosts((state) => state.acting[id] ?? false);
  const [trouble, setTrouble] = useState<{ message: string; problems: FieldProblems } | null>(null);
  const detail = `/expenses/fixed/${id}`;
  return (
    <FixedCostForm
      initial={original}
      repeats={repeats}
      fixedCost={opened}
      busy={busy}
      problems={trouble?.problems ?? {}}
      message={trouble?.message ?? null}
      cancelHref={detail}
      onSave={async (draft) => {
        const patch = fixedCostPatchOf(original, draft);
        if (!patch) return router.replace(detail);
        setTrouble(null);
        const outcome = await useFixedCosts.getState().change(id, patch);
        if (outcome.message !== undefined) return setTrouble(outcome);
        showToast(common("saved"));
        router.replace(detail);
      }}
    />
  );
}

export default function EditFixedCostPage() {
  const t = useTranslations("fixedCosts");
  const { fixedCostId } = useParams<{ fixedCostId: string }>();
  useFixedCostList();
  useEffect(() => void useFixedCosts.getState().read(fixedCostId), [fixedCostId]);
  const fixedCost = useFixedCosts((state) => state.known[fixedCostId]?.fixedCost);
  const missing = useFixedCosts((state) => state.missing[fixedCostId]);
  const list = useFixedCosts((state) => state.list);
  const error = useFixedCosts((state) => state.listError);
  const trouble = missing?.gone ? t("gone") : (missing?.message ?? error);
  return (
    <Page title={t("editTitle")} back={`/expenses/fixed/${fixedCostId}`}>
      {fixedCost && list ? <FixedCostEditor fixedCost={fixedCost} repeats={list.repeats} /> : trouble ? <Failure message={trouble} /> : <Loading />}
    </Page>
  );
}
