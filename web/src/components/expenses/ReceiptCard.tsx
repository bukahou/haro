"use client";

// 一张小票现在怎样：在读、等核对（写明为什么没有直接入账）、已入账（能撤销、拆开）、没读成、不在了。对话里的卡片、记账页上刚入账的、
// 核对那一页入了账以后都是它。写的都是服务端给的字，能做什么看 status、filing.change.undo；在读的自己隔几秒再取。
import { Check, FileWarning, Receipt as ReceiptIcon, RotateCcw, Undo2, type LucideIcon } from "lucide-react";
import { useTranslations } from "next-intl";
import Link from "next/link";
import { useEffect } from "react";

import type { Receipt, ReceiptCard, ReceiptStatus } from "@/api/generated/model";
import { StepNote } from "@/components/changes/parts";
import { Button, Ico, Spinner, Tag, type IcoTone } from "@/components/ui";
import { useChanges } from "@/stores/changes";
import { isReading, useReceipts, watchReceipt } from "@/stores/receipts";

// 状态以后会加新的值：没见过的用一般的样子
const looks: Partial<Record<ReceiptStatus, { icon: LucideIcon; tone: IcoTone }>> = {
  confirmed: { icon: Check, tone: "accent" },
  failed: { icon: FileWarning, tone: "danger" },
};

// useReceipt 跟着这张小票：手上没有的、还在读的自己去取（given：跟着别的一起给的那份，还没取过时先用它）。在别处撤销了、找回了入账的，重新取一次
export function useReceipt(receiptId: string, given?: Receipt | null) {
  const known = useReceipts((state) => state.known[receiptId]?.receipt) ?? given ?? undefined;
  const error = useReceipts((state) => state.errors[receiptId]);
  const undoneId = useReceipts((state) => state.undone[receiptId]);
  const changeId = known?.filing?.change?.change_id ?? undoneId;
  const change = useChanges((state) => (changeId ? state.known[changeId]?.change : undefined)) ?? known?.filing?.change ?? undefined;
  const stale = !!known && !!change && (known.filing ? change.undo.redo_available : change.undo.available); // 入了账的已经撤了，或者撤了的又找回来了
  const reading = !known || isReading(known);
  useEffect(() => (reading ? watchReceipt(receiptId) : undefined), [receiptId, reading]);
  useEffect(() => {
    if (stale) void useReceipts.getState().read(receiptId);
  }, [receiptId, stale]);
  return { receipt: known, error, change };
}

export function ReceiptCardView({ card, own = false, children }: { card: ReceiptCard; own?: boolean; children?: React.ReactNode }) {
  const t = useTranslations("expenses.card");
  const { receipt, error, change } = useReceipt(card.receipt_id, card.receipt);
  const again = useReceipts((state) => state.resubmitted[card.receipt_id]) || card.resubmitted;
  const acting = useChanges((state) => (change ? state.acting[change.change_id] : undefined));
  const trouble = useChanges((state) => (change ? state.troubles[change.change_id] : undefined));
  const { undo, redo } = useReceipts.getState();
  if (!receipt || error?.gone) {
    return (
      <div className="res-card">
        <span className="hstack sub">
          <ReceiptIcon size={16} aria-hidden />
          {(error?.gone ? null : card.note) ?? error?.message ?? t("gone")}
        </span>
      </div>
    );
  }
  const reading = isReading(receipt);
  const { filing, notes } = receipt;
  const look = looks[receipt.status] ?? { icon: ReceiptIcon, tone: "neutral" };
  const page = `/expenses/receipt/${receipt.receipt_id}`;
  return (
    <div className="res-card receipt-card">
      <div className="hstack" style={{ alignItems: "flex-start", gap: 12 }}>
        {reading ? (
          <span className="ico n">
            <Spinner />
          </span>
        ) : (
          <Ico icon={look.icon} tone={look.tone} />
        )}
        <div className="grow stack" style={{ gap: 6 }}>
          <div className="wrap items-center">
            <span className="b" role="status">
              {receipt.title}
            </span>
            {again && <Tag>{t("again")}</Tag>}
          </div>
          {receipt.detail &&
            (receipt.expense_id ? (
              <Link href={`/expenses/${receipt.expense_id}`} className="long-text">
                {receipt.detail}
              </Link>
            ) : (
              <div>{receipt.detail}</div>
            ))}
          {reading && <div className="sub">{t("reading")}</div>}
          {receipt.failure_message && <div className="sub">{receipt.failure_message}</div>}
          {notes.length > 0 && (
            <ul className="notes">
              {notes.map((note, index) => (
                <li key={index}>{note}</li>
              ))}
            </ul>
          )}
          {error && reading && <div className="cap">{error.message}</div>}
          <div className="card-acts">
            {filing && change?.undo.available && (
              <Button small icon={acting ? undefined : Undo2} disabled={!!acting} onClick={() => void undo(receipt)}>
                {acting && <Spinner />}
                {filing.undo_label}
              </Button>
            )}
            {!filing && !own && (
              <Button small href={page}>
                {t(reading ? "look" : receipt.status === "failed" ? "fix" : "review")}
              </Button>
            )}
            {!filing && !reading && change?.undo.redo_available && (
              <Button small kind="plain" icon={acting ? undefined : RotateCcw} disabled={!!acting} onClick={() => void redo(receipt.receipt_id)}>
                {acting && <Spinner />}
                {t("redo")}
              </Button>
            )}
            {children}
          </div>
          {filing && change && !change.undo.available && change.undo.reason && <div className="cap">{change.undo.reason}</div>}
          <StepNote trouble={trouble} said={[change?.undo.reason]} onRecheck={() => void useChanges.getState().recheck(change?.change_id ?? "")} />
        </div>
      </div>
    </div>
  );
}
