"use client";

// 一笔：在读时等着；读得准的直接入账，写明怎么入的、能撤销；别的核对草稿（为什么要看、看不清的标黄、算出来的写明）再入账，像是先前
// 记过的先选合进去还是另记；没读成的说原因（补一张 / 丢掉）。别处改过、重新读过了的，换成新的草稿并写明变了什么。
// 几张图都列着，能加、去掉、调顺序：改了就按新的几张重新读（服务端只按最后一次读）；草稿已经读好时先提醒手改的会被盖掉。
import { AlertTriangle } from "lucide-react";
import { useTranslations } from "next-intl";
import { useParams, useRouter } from "next/navigation";
import { useCallback, useEffect, useState } from "react";

import {
  addReceiptImage,
  confirmReceipt,
  discardReceipt,
  getReceiptImageById,
  removeReceiptImage,
  reorderReceiptImages,
} from "@/api/generated/expenses/expenses";
import type { ExpenseInput, Receipt } from "@/api/generated/model";
import { fieldProblemsOf, problemMessage, problemOf, type FieldProblems } from "@/api/problem";
import { FieldChanges } from "@/components/changes/parts";
import { draftDifferences } from "@/components/expenses/draftDifferences";
import { ExpenseForm, stateOfDraft } from "@/components/expenses/ExpenseForm";
import { ImageStrip, moved } from "@/components/expenses/ImageStrip";
import { choicesOf, MatchChoice, stillThere, type Choice } from "@/components/expenses/MatchChoice";
import { ReceiptCardView, useReceipt } from "@/components/expenses/ReceiptCard";
import { useCategories } from "@/components/expenses/useCategories";
import { confirmDialog, showToast } from "@/components/overlay";
import { Banner, Button, Failure, Loading, Page, Spinner } from "@/components/ui";
import { useTimeFormat } from "@/lib/format";
import { useAccount } from "@/stores/account";
import { nextRead, useChanges } from "@/stores/changes";
import { useReceipts } from "@/stores/receipts";

const patience = 5; // 连着这么多次没读到才报错：手机切换网络、锁屏时一次没连上很平常

export default function ReceiptPage() {
  const t = useTranslations();
  const router = useRouter();
  const time = useTimeFormat();
  const { receiptId } = useParams<{ receiptId: string }>();
  const categories = useCategories();
  const { receipt, error } = useReceipt(receiptId);
  const again = useReceipts((state) => state.resubmitted[receiptId]);
  const [busy, setBusy] = useState(false);
  const [problems, setProblems] = useState<FieldProblems>({});
  const [choice, setChoice] = useState<Choice | null>(null);
  const [seen, setSeen] = useState<Receipt | null>(null); // 主人正在核对的那一份草稿
  const [replaced, setReplaced] = useState<Receipt | null>(null); // 在别处改过图、重新读过了：先前核对的是这一份
  const [mine, setMine] = useState(false); // 是自己在这一页改的图，不用说变了什么
  const loadImage = useCallback((imageId: string) => getReceiptImageById(receiptId, imageId), [receiptId]);
  const ready = receipt?.status === "ready" && receipt.draft ? receipt : null;
  if (ready && ready.revision !== seen?.revision) {
    setSeen(ready);
    setReplaced(mine ? null : seen);
    setMine(false);
    setProblems({});
    setChoice(null);
  }

  // 打开时手上有的可能是旧的（从对话、清单点进来）：重新取一次；回到这个窗口时也是
  useEffect(() => {
    const read = () => document.visibilityState === "visible" && void useReceipts.getState().read(receiptId);
    read();
    document.addEventListener("visibilitychange", read);
    return () => document.removeEventListener("visibilitychange", read);
  }, [receiptId]);

  // 改图：服务端按新的几张重新读（回到 parsing）；草稿已经读好时先确认（手改过、还没入账的会被新读出的盖掉）
  const changeImages = (change: () => Promise<Receipt>) => {
    const run = async () => {
      setBusy(true);
      try {
        const changed = await change();
        setMine(true);
        useReceipts.getState().learn([changed], nextRead());
        void useAccount.getState().refresh(); // 侧栏上待处理小票的红点（重新读时不算等处理）
      } catch (failure) {
        showToast(problemMessage(failure));
        void useReceipts.getState().read(receiptId); // 多半是在别处变了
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

  const confirm = async (input: ExpenseInput) => {
    if (!receipt) return;
    setBusy(true);
    try {
      const picked = chosen === "separate" ? null : chosen;
      const expense = await confirmReceipt(receiptId, input, {
        revision: receipt.revision,
        ...(picked && ("mergeInto" in picked ? { merge_into: picked.mergeInto } : { fixed_cost_id: picked.fixedCostId, due_on: picked.dueOn })),
      });
      if (picked && "fixedCostId" in picked) useChanges.getState().announce(); // 那一次答过了：「等你处理」、固定支出那几页跟着变
      void useAccount.getState().refresh(); // 侧栏上待处理小票的红点
      void useReceipts.getState().read(receiptId); // 对话里的卡片跟着变
      showToast(t(!picked ? "expenses.confirmed" : "mergeInto" in picked ? "expenses.match.merged" : "expenses.match.answered"));
      router.replace(`/expenses/${expense.expense_id}`);
    } catch (failure) {
      setProblems(fieldProblemsOf(failure));
      const code = problemOf(failure)?.code;
      if (code === "conflict" || code === "not_found") await useReceipts.getState().read(receiptId); // 在别处变了：看新的那份，写明变了什么
      const latest = useReceipts.getState().known[receiptId]?.receipt;
      if (latest?.revision === receipt.revision && latest.status === receipt.status) showToast(problemMessage(failure)); // 换成新的那份了的，页面上写着
      setBusy(false);
    }
  };

  const discard = () =>
    confirmDialog({
      title: t("expenses.discardTitle"),
      body: t("expenses.discardBody"),
      confirm: t("expenses.discard"),
      cancel: t("common.cancel"),
      run: async () => {
        await discardReceipt(receiptId);
        useReceipts.getState().forget(receiptId, null); // 对话里的卡片跟着变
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
      addOne
      onMove={(from, to) => changeImages(() => reorderReceiptImages(receiptId, { image_ids: moved(receipt.images, from, to) }))}
      onRemove={(imageId) => changeImages(() => removeReceiptImage(receiptId, imageId))}
      onAdd={([file]) => changeImages(() => addReceiptImage(receiptId, file))}
    />
  );

  const handedIn = again && (
    <div className="mb-3.5">
      <Banner tone="accent">{t("expenses.handedIn")}</Banner>
    </div>
  );
  // 选好的那一笔、那一次要还在、还能选（别处可能删了、又给它加了小票、已经答过了）
  const chosen = choice && receipt && stillThere(choice, receipt) ? choice : null;

  if (error && (error.gone || !receipt || error.missed >= patience)) {
    return (
      <Page title={t("expenses.receipt")} back="/expenses/new">
        <Failure message={error.message || t("expenses.card.gone")} />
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
        {handedIn}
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
  // 入了账的（读得准自动入的、合进一笔的、主人确认的）：怎么入的、能不能撤，都是那张卡片
  if (receipt.status === "confirmed" || !receipt.draft) {
    return (
      <Page title={t("expenses.receipt")} back="/expenses">
        <ReceiptCardView own card={{ receipt_id: receiptId, receipt, note: null }} />
        {receipt.expense_id && (
          <div className="actions">
            <Button href={`/expenses/${receipt.expense_id}`}>{t("expenses.openExpense")}</Button>
          </div>
        )}
      </Page>
    );
  }
  const choices = choicesOf(receipt);
  const remarks = receipt.notes.filter((note) => !choices.some((match) => match.note === note)); // 像先前记过的几笔、像固定支出的单据，下面让主人选，不写两遍
  const stale = replaced && draftDifferences(replaced, receipt, {
    merchant: t("expenses.stale.merchant"),
    spent: t("expenses.stale.spent"),
    total: t("expenses.stale.total"),
    items: t("expenses.stale.items"),
    images: t("expenses.stale.images"),
    time: time.dateTime,
    itemsCount: (count) => t("expenses.stale.itemsCount", { count }),
    imagesCount: (count) => t("expenses.stale.imagesCount", { count }),
  });
  return (
    <Page title={t("expenses.reviewTitle")} back="/expenses/new" wide>
      {handedIn}
      {stale && (
        <div className="mb-3.5" role="alert">
          <Banner tone="danger" icon={AlertTriangle}>
            <div className="b">{t("expenses.stale.title")}</div>
            <div>{t(stale.length ? "expenses.stale.body" : "expenses.stale.same")}</div>
            <FieldChanges fields={stale} />
          </Banner>
        </div>
      )}
      <div className="mb-3.5">
        <Banner>
          {remarks.length > 0 && (
            <ul className="notes mb-1.5">
              {remarks.map((note, index) => (
                <li key={index}>{note}</li>
              ))}
            </ul>
          )}
          {t("expenses.reviewHint")}
        </Banner>
      </div>
      {choices.length > 0 && (
        <div className="mb-3.5">
          <MatchChoice receipt={receipt} choice={chosen} onChoose={setChoice} />
        </div>
      )}
      <div className="draft-layout">
        <div>{images}</div>
        <div className="card">
          <ExpenseForm
            key={receipt.revision}
            initial={stateOfDraft(receipt.draft)}
            uncertain={receipt.draft.uncertain}
            categories={categories}
            busy={busy}
            problems={problems}
            submitLabel={t(chosen && chosen !== "separate" && "mergeInto" in chosen ? "expenses.match.merge" : "expenses.confirm")}
            blocked={choices.length > 0 && !chosen ? t("expenses.match.choose") : undefined}
            secondary={
              <Button kind="plain" onClick={discard}>
                {t("expenses.discard")}
              </Button>
            }
            onSubmit={(input) => void confirm(input)}
          />
        </div>
      </div>
    </Page>
  );
}
