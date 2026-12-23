"use client";

// 固定支出：看着像固定支出的规律（要不要）、在等他说这次多少的几次在最上面，下面是全部（在记的在前、停了的在后），一个月合计大约多少。先后、写的字都是服务端给的。
import { Plus, Repeat } from "lucide-react";
import { useTranslations } from "next-intl";
import Link from "next/link";

import { AskForm } from "@/components/fixedCosts/AskForm";
import { FixedCostRow } from "@/components/fixedCosts/FixedCostRow";
import { HintActions } from "@/components/fixedCosts/HintActions";
import { useFixedCostList } from "@/components/fixedCosts/useFixedCostList";
import { Button, Empty, Failure, Group, Loading, Page, SecTitle } from "@/components/ui";
import { useMoneyFormat } from "@/lib/format";
import { useClientConfig } from "@/stores/clientConfig";
import { useFixedCosts } from "@/stores/fixedCosts";

export default function FixedCostsPage() {
  const t = useTranslations("fixedCosts");
  const money = useMoneyFormat();
  useFixedCostList();
  const { list, order, known, listError } = useFixedCosts();
  const max = useClientConfig((state) => state.config?.limits.fixed_costs_max);
  const all = order.flatMap((id) => known[id]?.fixedCost ?? []);
  const active = all.filter((one) => one.state === "active");
  const stopped = all.filter((one) => one.state !== "active");
  const asks = all.flatMap((one) => one.asking.map((ask) => ({ one, ask }))).sort((a, b) => b.ask.due_on.localeCompare(a.ask.due_on));
  const hints = list?.hints ?? [];
  return (
    <Page
      title={t("title")}
      back="/expenses"
      sub={t("intro")}
      actions={
        <Button small kind="solid" href="/expenses/fixed/new" icon={Plus}>
          {t("add")}
        </Button>
      }
    >
      {listError && (
        <div className="mb-3">
          <Failure message={listError} />
        </div>
      )}
      {!list && !listError && <Loading />}
      {hints.length > 0 && (
        <>
          <SecTitle>{t("hints")}</SecTitle>
          <Group>
            {hints.map((hint) => (
              <div key={hint.hint_id} className="ask-row">
                <div className="between" style={{ alignItems: "baseline" }}>
                  <span className="b two-lines">{hint.name}</span>
                  <span className="amount">{money(hint.amount)}</span>
                </div>
                <div className="cap">{hint.note}</div>
                <HintActions hintId={hint.hint_id} />
              </div>
            ))}
          </Group>
        </>
      )}
      {asks.length > 0 && (
        <>
          <SecTitle>{t("asks")}</SecTitle>
          <Group>
            {asks.map(({ one, ask }) => (
              <div key={`${one.fixed_cost_id}:${ask.due_on}`} className="ask-row">
                <Link className="b two-lines ask-name" href={`/expenses/fixed/${one.fixed_cost_id}`}>
                  {one.name}
                </Link>
                <div className="cap">{ask.label}</div>
                <AskForm fixedCostId={one.fixed_cost_id} dueOn={ask.due_on} what={`${one.name}，${ask.label}`} currency={one.currency} symbol={one.currency_symbol} />
              </div>
            ))}
          </Group>
        </>
      )}
      {list && !all.length && (
        <div className={hints.length ? "mt-3" : undefined}>
          <Empty icon={Repeat}>{t("empty")}</Empty>
        </div>
      )}
      {active.length > 0 && (
        <>
          <SecTitle>{max === undefined ? t("active") : t("activeCount", { count: all.length, max })}</SecTitle>
          {list?.monthly_note && <p className="monthly-note">{list.monthly_note}</p>}
          <Group>
            {active.map((one) => (
              <FixedCostRow key={one.fixed_cost_id} fixedCost={one} />
            ))}
          </Group>
        </>
      )}
      {stopped.length > 0 && (
        <>
          <SecTitle>{t("stopped")}</SecTitle>
          <Group>
            {stopped.map((one) => (
              <FixedCostRow key={one.fixed_cost_id} fixedCost={one} />
            ))}
          </Group>
        </>
      )}
    </Page>
  );
}
