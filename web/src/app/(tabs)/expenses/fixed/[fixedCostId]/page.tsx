"use client";

// 一条固定支出：多少、多久一次、下一次哪天；在等他说的几次能当场填；还没到日子的能先说好这次多少。改、停、重开、删（记过的账都留着，删了能找回）。
import { Pause, Pencil, Play, Repeat, Trash2 } from "lucide-react";
import { useFormatter, useTranslations } from "next-intl";
import { useParams, useRouter } from "next/navigation";
import { useCallback, useEffect, useState } from "react";

import type { FixedCost } from "@/api/generated/model";
import { LongText } from "@/components/changes/parts";
import { useUndoToast } from "@/components/changes/useUndoToast";
import { AskForm } from "@/components/fixedCosts/AskForm";
import { confirmDialog, showToast } from "@/components/overlay";
import { Button, Failure, Group, Ico, KV, KVRow, Loading, Page, SecTitle, Spinner, Tag } from "@/components/ui";
import { dateOfKey } from "@/lib/calendarDays";
import { useRereading } from "@/lib/rereading";
import { useChanges } from "@/stores/changes";
import { useFixedCosts } from "@/stores/fixedCosts";

function FixedCostCard({ fixedCost }: { fixedCost: FixedCost }) {
  const t = useTranslations("fixedCosts");
  const common = useTranslations("common");
  const form = useTranslations("expenses.form");
  const format = useFormatter();
  const router = useRouter();
  const showWithUndo = useUndoToast();
  const [early, setEarly] = useState(false); // 在先说下一次多少
  const id = fixedCost.fixed_cost_id;
  const acting = useFixedCosts((state) => state.acting[id] ?? false);
  const day = (key: string) => format.dateTime(dateOfKey(key), { year: "numeric", month: "long", day: "numeric" });
  const setPaused = async (paused: boolean) => {
    const outcome = await useFixedCosts.getState().change(id, { paused });
    if (outcome.message !== "") showToast(outcome.message ?? t(paused ? "pausedDone" : "resumedDone"));
  };
  const remove = async () => {
    await useFixedCosts.getState().remove(id);
    showWithUndo(t("deleted"), { kind: ["fixed_cost"], action: ["deleted"] }, id, () => router.push(`/expenses/fixed/${id}`));
    router.replace("/expenses/fixed");
  };
  return (
    <div className="card stack break-anywhere">
      <div className="hstack" style={{ alignItems: "flex-start", gap: 12 }}>
        <Ico icon={Repeat} tone={fixedCost.can_pause ? "accent" : "neutral"} />
        <div className="grow b">
          <LongText text={fixedCost.name} />
        </div>
        <Tag tone={fixedCost.state === "active" ? "accent" : "neutral"}>{fixedCost.state_label}</Tag>
      </div>
      <div className={fixedCost.amount ? "stat num" : "b"}>{fixedCost.amount_label}</div>
      <KV>
        <KVRow label={t("form.repeat")}>{fixedCost.repeat_label}</KVRow>
        {fixedCost.next_label && (
          <KVRow label={t("next")}>
            {fixedCost.next_label}
            {fixedCost.next && !early && (
              <div>
                <button type="button" className="sec-link check-link" onClick={() => setEarly(true)}>
                  {t(fixedCost.next_amount ? "sayAgain" : "sayEarly")}
                </button>
              </div>
            )}
          </KVRow>
        )}
        {fixedCost.last && <KVRow label={t("last")}>{day(fixedCost.last)}</KVRow>}
        <KVRow label={t("since")}>{day(fixedCost.start)}</KVRow>
        <KVRow label={form("category")}>{fixedCost.category?.name ?? form("noCategory")}</KVRow>
        {fixedCost.payment_method && <KVRow label={form("payment")}>{fixedCost.payment_method}</KVRow>}
        {fixedCost.note && (
          <KVRow label={form("note")}>
            <LongText text={fixedCost.note} />
          </KVRow>
        )}
      </KV>
      {early && fixedCost.next && (
        <div className="early">
          <div className="cap">{t("earlyHint")}</div>
          <AskForm early fixedCostId={id} dueOn={fixedCost.next} what={`${fixedCost.name}，${day(fixedCost.next)}`} currency={fixedCost.currency} symbol={fixedCost.currency_symbol} onAnswered={() => setEarly(false)} />
        </div>
      )}
      <div className="actions" style={{ marginTop: 4 }}>
        {fixedCost.can_resume && (
          <Button kind="solid" icon={acting ? undefined : Play} disabled={acting} onClick={() => void setPaused(false)}>
            {acting && <Spinner />}
            {t("resume")}
          </Button>
        )}
        <Button icon={Pencil} href={`/expenses/fixed/${id}/edit`}>
          {common("edit")}
        </Button>
        {fixedCost.can_pause && (
          <Button icon={acting ? undefined : Pause} disabled={acting} onClick={() => void setPaused(true)}>
            {acting && <Spinner />}
            {t("pause")}
          </Button>
        )}
        <Button
          kind="danger"
          icon={Trash2}
          onClick={() =>
            confirmDialog({
              title: t("deleteTitle"),
              body: <span className="break-anywhere">{t("deleteBody", { name: fixedCost.name })}</span>,
              confirm: common("delete"),
              cancel: common("cancel"),
              run: remove,
            })
          }
        >
          {common("delete")}
        </Button>
      </div>
    </div>
  );
}

export default function FixedCostPage() {
  const t = useTranslations("fixedCosts");
  const { fixedCostId } = useParams<{ fixedCostId: string }>();
  const fixedCost = useFixedCosts((state) => state.known[fixedCostId]?.fixedCost);
  const missing = useFixedCosts((state) => state.missing[fixedCostId]);
  const touched = useChanges((changes) => changes.touched);
  const read = useCallback(() => void useFixedCosts.getState().read(fixedCostId), [fixedCostId]);
  useEffect(read, [read, touched]);
  useRereading(read);
  return (
    <Page title={t("one")} back="/expenses/fixed">
      {!fixedCost && !missing && <Loading />}
      {missing && (
        <div className="mb-3">
          <Failure message={missing.gone ? t("gone") : missing.message} />
        </div>
      )}
      {fixedCost && fixedCost.asking.length > 0 && (
        <>
          <SecTitle>{t("asks")}</SecTitle>
          <Group className="mb-3">
            {fixedCost.asking.map((ask) => (
              <div key={ask.due_on} className="ask-row">
                <div>{ask.label}</div>
                <AskForm fixedCostId={fixedCostId} dueOn={ask.due_on} what={`${fixedCost.name}，${ask.label}`} currency={fixedCost.currency} symbol={fixedCost.currency_symbol} />
              </div>
            ))}
          </Group>
        </>
      )}
      {fixedCost && <FixedCostCard fixedCost={fixedCost} />}
      {fixedCost && <p className="cap mt-3">{t("kept")}</p>}
    </Page>
  );
}
