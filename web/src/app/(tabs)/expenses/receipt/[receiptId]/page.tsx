"use client";

// 一笔：在读时等着（每隔一会儿问一次），读好了核对草稿（看不清的标黄）再入账，没读成的说原因（补一张 / 丢掉）。
// 几张图都列着，能加、去掉、调顺序：改了就按新的几张重新读（服务端只按最后一次读）；草稿已经读好时先提醒手改的会被盖掉。
import { AlertTriangle } from "lucide-react";
import { useTranslations } from "next-intl";
import { useParams, useRouter } from "next/navigation";
import { useCallback, useEffect, useState } from "react";

import {
  addReceiptImage,
  confirmReceipt,
  discardReceipt,
  getReceipt,
  getReceiptImageById,
  removeReceiptImage,
  reorderReceiptImages,
} from "@/api/generated/expenses/expenses";
import type { Receipt } from "@/api/generated/model";
import { fieldProblemsOf, problemMessage, problemOf, type FieldProblems } from "@/api/problem";
import { ExpenseForm, stateOfDraft } from "@/components/expenses/ExpenseForm";
import { ImageStrip, moved } from "@/components/expenses/ImageStrip";
import { useCategories } from "@/components/expenses/useCategories";
import { confirmDialog, showToast } from "@/components/overlay";
import { Banner, Button, Failure, Loading, Page, Spinner } from "@/components/ui";
import { useAccount } from "@/stores/account";

const pollMillis = 2000;
const patience = 5; // 连着这么多次没读到才报错

export default function ReceiptPage() {
  const t = useTranslations();
  const router = useRouter();
  const { receiptId } = useParams<{ receiptId: string }>();
  const categories = useCategories();
  const [receipt, setReceipt] = useState<Receipt | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [problems, setProblems] = useState<FieldProblems>({});
  const [round, setRound] = useState(0); // 改了图：重新开始问
  const loadImage = useCallback((imageId: string) => getReceiptImageById(receiptId, imageId), [receiptId]);

  useEffect(() => {
    let alive = true;
    let timer: ReturnType<typeof setTimeout> | undefined;
    let missed = 0;
    const poll = async () => {
      try {
        const latest = await getReceipt(receiptId);
        if (!alive) return;
        missed = 0;
        setError(null);
        setReceipt(latest);
        if (latest.status === "parsing") timer = setTimeout(() => void poll(), pollMillis);
      } catch (failure) {
        if (!alive) return;
        // 手机切换网络、锁屏时一次没连上很平常：接着问；说不在了的就不问了
        const gone = problemOf(failure)?.code === "not_found";
        if (gone || ++missed >= patience) setError(problemMessage(failure));
        if (!gone) timer = setTimeout(() => void poll(), pollMillis * Math.min(missed, patience));
      }
    };
    void poll();
    return () => {
      alive = false;
      clearTimeout(timer);
    };
  }, [receiptId, round]);

  // 改图：服务端按新的几张重新读（回到 parsing）；草稿已经读好时先确认（手改过、还没入账的会被新读出的盖掉）
  const changeImages = (change: () => Promise<Receipt>) => {
    const run = async () => {
      setBusy(true);
      try {
        setReceipt(await change());
        setProblems({});
        setRound((value) => value + 1);
        void useAccount.getState().refresh(); // 侧栏上待处理小票的红点（重新读时不算等处理）
      } catch (failure) {
        showToast(problemMessage(failure));
      } finally {
        setBusy(false);
      }
    };
    if (receipt?.status !== "ready") {
      void run();
      return;
    }
    confirmDialog({
      title: t("expenses.images.rereadTitle"),
      body: t("expenses.images.rereadBody"),
      confirm: t("expenses.images.reread"),
      cancel: t("common.cancel"),
      run,
    });
  };

  const discard = () =>
    confirmDialog({
      title: t("expenses.discardTitle"),
      body: t("expenses.discardBody"),
      confirm: t("expenses.discard"),
      cancel: t("common.cancel"),
      run: async () => {
        await discardReceipt(receiptId);
        void useAccount.getState().refresh(); // 侧栏上待处理小票的红点
        router.replace("/expenses");
      },
    });

  const images = receipt && (
    <ImageStrip
      ids={receipt.images}
      load={loadImage}
      busy={busy}
      minCount={1}
      onMove={(from, to) => changeImages(() => reorderReceiptImages(receiptId, { image_ids: moved(receipt.images, from, to) }))}
      onRemove={(imageId) => changeImages(() => removeReceiptImage(receiptId, imageId))}
      onAdd={(file) => changeImages(() => addReceiptImage(receiptId, file))}
    />
  );

  if (error) {
    return (
      <Page title={t("expenses.receipt")} back="/expenses/new">
        <Failure message={error} />
      </Page>
    );
  }
  if (!receipt) {
    return (
      <Page title={t("expenses.receipt")} back="/expenses/new">
        <Loading />
      </Page>
    );
  }
  if (receipt.status === "parsing") {
    return (
      <Page title={t("expenses.receipt")} back="/expenses/new">
        <div className="card flex flex-wrap items-start gap-5">
          <div className="w-40">{images}</div>
          <div className="stack" style={{ gap: 8 }}>
            <span className="hstack b">
              <Spinner large />
              {t("expenses.parsing")}
            </span>
            <span className="sub">{t("expenses.parsingHint")}</span>
            <span className="cap">{t("expenses.parsingLeave")}</span>
          </div>
        </div>
      </Page>
    );
  }
  if (receipt.status === "failed") {
    return (
      <Page title={t("expenses.receipt")} back="/expenses/new">
        <div className="card stack items-center text-center">
          <Banner tone="danger" icon={AlertTriangle}>
            {receipt.failure_message ?? t("expenses.failedFallback")}
          </Banner>
          <p className="sub">{t("expenses.images.failedHint")}</p>
          <div className="w-40">{images}</div>
          <div className="actions justify-center">
            <Button kind="solid" href="/expenses/new">
              {t("expenses.retake")}
            </Button>
            <Button kind="plain" onClick={discard}>
              {t("expenses.discard")}
            </Button>
          </div>
        </div>
      </Page>
    );
  }
  if (receipt.status !== "confirmed" && (receipt.status !== "ready" || !receipt.draft)) {
    return (
      <Page title={t("expenses.receipt")} back="/expenses">
        <Banner>{t("expenses.unknownStatus")}</Banner>
      </Page>
    );
  }
  if (receipt.status === "confirmed" || !receipt.draft) {
    return (
      <Page title={t("expenses.receipt")} back="/expenses">
        <Banner tone="accent">{t("expenses.alreadyConfirmed")}</Banner>
        {receipt.expense_id && (
          <div className="actions">
            <Button href={`/expenses/${receipt.expense_id}`}>{t("expenses.openExpense")}</Button>
          </div>
        )}
      </Page>
    );
  }
  return (
    <Page title={t("expenses.reviewTitle")} back="/expenses/new" wide>
      <div className="mb-3.5">
        <Banner>{t("expenses.reviewHint")}</Banner>
      </div>
      <div className="draft-layout">
        <div>{images}</div>
        <div className="card">
          <ExpenseForm
            initial={stateOfDraft(receipt.draft)}
            uncertain={receipt.draft.uncertain}
            categories={categories}
            busy={busy}
            problems={problems}
            submitLabel={t("expenses.confirm")}
            secondary={
              <Button kind="plain" onClick={discard}>
                {t("expenses.discard")}
              </Button>
            }
            onSubmit={async (input) => {
              setBusy(true);
              try {
                const expense = await confirmReceipt(receiptId, input);
                void useAccount.getState().refresh(); // 侧栏上待处理小票的红点
                showToast(t("expenses.confirmed"));
                router.replace(`/expenses/${expense.expense_id}`);
              } catch (failure) {
                setProblems(fieldProblemsOf(failure));
                showToast(problemMessage(failure));
                setBusy(false);
              }
            }}
          />
        </div>
      </div>
    </Page>
  );
}
