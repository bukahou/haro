"use client";

// 记一笔：交小票、发票、收据或订单页的截图，一张或几张（一张长小票分几段拍、小票加刷卡单……；交之前能调顺序、去掉），
// 可以先点分类、写一句说明，后台把几张一起读：读得准的直接入账，别的等核对；还没入账的列在下面。
import { Camera, Receipt as ReceiptIcon, Upload } from "lucide-react";
import { useTranslations } from "next-intl";
import { useRouter } from "next/navigation";
import { useCallback, useEffect, useMemo, useState } from "react";

import { listReceipts } from "@/api/generated/expenses/expenses";
import type { Receipt, ReceiptStatus } from "@/api/generated/model";
import { problemMessage } from "@/api/problem";
import { uploadReceiptImages } from "@/api/receipts";
import { ImageStrip, moved } from "@/components/expenses/ImageStrip";
import { useReceipt } from "@/components/expenses/ReceiptCard";
import { useCategories } from "@/components/expenses/useCategories";
import { showToast } from "@/components/overlay";
import { imageTypes, PictureInput } from "@/components/PictureInput";
import { Button, Card, Field, Group, ListRow, Page, SecTitle, Spinner, Tag } from "@/components/ui";
import { useTimeFormat } from "@/lib/format";
import { useApi } from "@/lib/useApi";
import { nextRead } from "@/stores/changes";
import { useClientConfig } from "@/stores/clientConfig";
import { useReceipts } from "@/stores/receipts";

const loadReceipts = () => listReceipts();
const statusTone: Record<ReceiptStatus, "warn" | "accent" | "danger" | "neutral"> = { parsing: "warn", ready: "accent", failed: "danger", confirmed: "neutral" };

// 还没入账的一张：在读的自己跟着变
function OpenReceiptRow({ given }: { given: Receipt }) {
  const t = useTranslations("expenses");
  const time = useTimeFormat();
  const receipt = useReceipt(given.receipt_id).receipt ?? given;
  return (
    <ListRow
      href={`/expenses/receipt/${receipt.receipt_id}`}
      icon={ReceiptIcon}
      tone={receipt.status === "ready" ? "accent" : "neutral"}
      title={receipt.detail ?? t("receiptUntitled")}
      sub={time.dateTime(receipt.created_at)}
      right={<Tag tone={statusTone[receipt.status] ?? "neutral"}>{t.has(`receiptStatus.${receipt.status}`) ? t(`receiptStatus.${receipt.status}`) : receipt.title}</Tag>}
    />
  );
}

export default function NewReceiptPage() {
  const t = useTranslations("expenses");
  const router = useRouter();
  const categories = useCategories();
  const maxBytes = useClientConfig((state) => state.config?.limits.attachment_max_bytes);
  const maxImages = useClientConfig((state) => state.config?.limits.receipt_max_images ?? 1);
  const keepDays = useClientConfig((state) => state.config?.limits.receipt_keep_days);
  const open = useApi(loadReceipts, { live: true });
  useEffect(() => {
    if (open.data) useReceipts.getState().learn(open.data, nextRead());
  }, [open.data]);
  const [category, setCategory] = useState("");
  const [note, setNote] = useState("");
  const [busy, setBusy] = useState(false);
  const [dragging, setDragging] = useState(false);
  // 选好、还没交的几张（按顺序）；编号只在本页用
  const [picked, setPicked] = useState<{ key: string; file: File }[]>([]);
  const pickedFiles = useMemo(() => new Map(picked.map((item) => [item.key, item.file])), [picked]);
  const loadPicked = useCallback((key: string) => Promise.resolve(pickedFiles.get(key) ?? new Blob()), [pickedFiles]);

  const pick = (files: File[]) => {
    const images = files.filter((file) => file.type.startsWith("image/"));
    if (maxBytes && images.some((file) => file.size > maxBytes)) {
      showToast(t("imageTooLarge", { mb: Math.floor(maxBytes / 1024 / 1024) }));
      return;
    }
    const room = maxImages - picked.length;
    if (images.length > room) showToast(t("images.tooMany", { max: maxImages }));
    setPicked([...picked, ...images.slice(0, Math.max(room, 0)).map((file) => ({ key: crypto.randomUUID(), file }))]);
  };

  const send = async () => {
    if (!picked.length) return;
    setBusy(true);
    try {
      const receipt = await uploadReceiptImages(
        picked.map((item) => item.file),
        { ...(category ? { category } : {}), ...(note.trim() ? { note: note.trim() } : {}) },
      );
      useReceipts.getState().learn([receipt], nextRead()); // 交过的（resubmitted）记在这里，下一页写明
      router.push(`/expenses/receipt/${receipt.receipt_id}`);
    } catch (failure) {
      showToast(problemMessage(failure));
      setBusy(false);
    }
  };

  return (
    <Page title={t("new")} back="/expenses">
      <label
        className="drop"
        style={dragging ? { borderColor: "var(--accent-ink)" } : undefined}
        onDragOver={(event) => {
          event.preventDefault();
          setDragging(true);
        }}
        onDragLeave={() => setDragging(false)}
        onDrop={(event) => {
          event.preventDefault();
          setDragging(false);
          pick([...event.dataTransfer.files]);
        }}
      >
        {busy ? <Spinner large /> : <Upload size={32} aria-hidden />}
        <span className="b">{busy ? t("uploading") : t("dropTitle")}</span>
        <span className="sub">{t("dropHint", { max: maxImages })}</span>
        <span className="btn sm solid mt-1.5">{t("pick")}</span>
        <input
          type="file"
          accept={imageTypes}
          multiple
          hidden
          disabled={busy || picked.length >= maxImages}
          onChange={(event) => {
            pick([...(event.target.files ?? [])]);
            event.target.value = "";
          }}
        />
      </label>
      {picked.length < maxImages && (
        <PictureInput shoot onPick={pick} disabled={busy} label={t("shoot")} className="btn block mt-3">
          <Camera size={18} aria-hidden />
          {t("shoot")}
        </PictureInput>
      )}
      {picked.length > 0 && (
        <Card title={t("images.pickedTitle", { count: picked.length })} className="mt-4">
          <p className="sub mb-3">{t("images.pickedHint")}</p>
          <ImageStrip
            grid
            ids={picked.map((item) => item.key)}
            load={loadPicked}
            busy={busy}
            onMove={(from, to) => setPicked(moved(picked, from, to))}
            onRemove={(key) => setPicked(picked.filter((item) => item.key !== key))}
            onAdd={pick}
          />
          <div className="actions">
            <Button kind="solid" disabled={busy} onClick={() => void send()}>
              {t("images.send", { count: picked.length })}
            </Button>
            <Button kind="plain" disabled={busy} onClick={() => setPicked([])}>
              {t("images.clear")}
            </Button>
          </div>
        </Card>
      )}
      <Card title={t("hintTitle")} className="mt-4">
        <div className="form-grid">
          <Field label={t("form.category")}>
            <select className="input" value={category} onChange={(event) => setCategory(event.target.value)}>
              <option value="">{t("letHaroGuess")}</option>
              {categories.map((item) => (
                <option key={item.key} value={item.key}>
                  {item.name}
                </option>
              ))}
            </select>
          </Field>
          <Field label={t("hintNote")}>
            <input className="input" value={note} maxLength={1000} placeholder={t("hintNotePlaceholder")} onChange={(event) => setNote(event.target.value)} />
          </Field>
        </div>
      </Card>
      {keepDays !== undefined && <p className="cap mt-3">{t("receiptPolicy", { days: keepDays })}</p>}
      {open.data && open.data.length > 0 && (
        <>
          <SecTitle>{t("openTitle")}</SecTitle>
          <Group>
            {open.data.map((receipt) => (
              <OpenReceiptRow key={receipt.receipt_id} given={receipt} />
            ))}
          </Group>
        </>
      )}
    </Page>
  );
}
