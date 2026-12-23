"use client";

// 记着的一条：点开能改（内容、放哪一组、什么时候带着）、去掉、去看是哪次聊天说的；去掉了的能找回。写的字都是服务端给的。
import clsx from "clsx";
import { ChevronDown } from "lucide-react";
import { useTranslations } from "next-intl";
import Link from "next/link";
import { useId, useRef, useState } from "react";

import type { MemoryItem } from "@/api/generated/model";
import { turnAnchor } from "@/components/outreach/target";
import { showToast } from "@/components/overlay";
import { Banner, Button, Failure, Spinner, Tag } from "@/components/ui";
import { useTimeFormat } from "@/lib/format";
import { useSeen } from "@/lib/useSeen";
import { useMemory } from "@/stores/memory";

import { MemoryForm, type GroupName } from "./MemoryForm";

export const talkHref = ({ conversation_id, seq }: { conversation_id: string; seq: number }) => `/chat/${conversation_id}#${turnAnchor(seq)}`;

// useRemoval 去掉一条：马上去掉，轻提示上能找回；没去成的给说明
function useRemoval() {
  const t = useTranslations("memory");
  const { remove, restore } = useMemory.getState();
  return async (itemId: string): Promise<string | null> => {
    const outcome = await remove(itemId);
    if (outcome.message !== undefined) return outcome.gone ? (showToast(t("gone")), null) : outcome.message || null;
    showToast(t("removed"), {
      label: t("restore"),
      run: async () => {
        const back = await restore(itemId);
        showToast(back.message ?? back.item?.notice ?? t("restored"));
      },
    });
    return null;
  };
}

interface MemoryRowProps {
  item: MemoryItem;
  groups: GroupName[];
  quick?: boolean; // 不用点开就有「去掉」（最近新记的、要挑的）
  lighter?: boolean; // 再给一个「改成用到时再找」（要挑的）
  leftOut?: boolean; // 标着每次带着、位置不够没带上
  watchSeen?: boolean; // 在屏幕上出现过就算看过
  onWritten?: (group: string) => void; // 搜到的是自己写的大段里的一行：去改那一段
}

export function MemoryRow({ item, groups, quick, lighter, leftOut, watchSeen, onWritten }: MemoryRowProps) {
  const t = useTranslations("memory");
  const common = useTranslations("common");
  const time = useTimeFormat();
  const busy = useMemory((state) => state.acting[item.item_id] ?? false);
  const [open, setOpen] = useState(false);
  const [editing, setEditing] = useState(false);
  const [notice, setNotice] = useState<string | null>(null);
  const [trouble, setTrouble] = useState<string | null>(null);
  const box = useRef<HTMLDivElement>(null);
  const body = useId();
  const removal = useRemoval();
  useSeen(box, watchSeen ? item.item_id : null, !item.is_new, useMemory.getState().saw);
  const gone = item.removed_at !== null;
  const remove = async () => setTrouble(await removal(item.item_id));
  const restore = async () => {
    const back = await useMemory.getState().restore(item.item_id);
    if (back.message !== undefined) return back.gone ? showToast(t("gone")) : setTrouble(back.message || null);
    showToast(back.item?.notice ?? t("restored"));
  };
  const lighten = async () => {
    const outcome = await useMemory.getState().edit(item, { carry: "none" });
    if (outcome.message !== undefined) return outcome.gone ? showToast(t("gone")) : setTrouble(outcome.message || null);
    showToast(common("saved"));
  };
  if (editing) {
    return (
      <div className="memory-row" ref={box}>
        <MemoryForm
          item={item}
          groups={groups}
          onCancel={() => setEditing(false)}
          onSave={async (patch) => {
            const outcome = await useMemory.getState().edit(item, patch);
            if (outcome.message !== undefined && outcome.gone) showToast(t("gone"));
            if (outcome.message !== undefined) return outcome;
            setEditing(false);
            setNotice(outcome.item?.notice ?? null);
            showToast(common("saved"));
            return null;
          }}
        />
      </div>
    );
  }
  const when = item.removed_at
    ? item.restorable_until
      ? t("removedAt", { time: time.moment(item.removed_at), until: time.day(item.restorable_until) })
      : t("removedAtOnly", { time: time.moment(item.removed_at) })
    : [item.source_label ?? (item.recorded_at && t("recordedAt", { time: time.moment(item.recorded_at) })), open && item.edited_at && t("changedAt", { time: time.moment(item.edited_at) })].filter(Boolean).join(" · ");
  const acts = item.can_edit || item.can_remove || item.source !== null;
  return (
    <div className="memory-row" ref={box}>
      <div className="memory-line">
        <button type="button" className="memory-main" aria-expanded={open} aria-controls={open ? body : undefined} onClick={() => setOpen(!open)}>
          <span className={clsx("memory-text", gone && "mut", !open && "folded")}>{item.text}</span>
          <span className="memory-meta">
            {item.is_new && <Tag tone="accent">{t("new")}</Tag>}
            {item.carry_label && <Tag tone="accent">{item.carry_label}</Tag>}
            {leftOut && <Tag tone="warn">{t("leftOut")}</Tag>}
            <span>{[item.origin_label, when].filter(Boolean).join(" · ")}</span>
          </span>
        </button>
        {!quick && !gone && <ChevronDown size={16} className="chev" aria-hidden />}
        {quick && item.can_remove && (
          <Button small kind="plain" disabled={busy} onClick={() => void remove()}>
            {t("remove")}
          </Button>
        )}
        {gone && (
          <Button small disabled={busy} onClick={() => void restore()}>
            {busy && <Spinner />}
            {t("restore")}
          </Button>
        )}
      </div>
      {open && !gone && (acts || onWritten) && (
        <div className="card-acts" id={body}>
          {item.can_edit && (
            <Button small onClick={() => (setNotice(null), setTrouble(null), setEditing(true))}>
              {common("edit")}
            </Button>
          )}
          {!item.can_edit && onWritten && (
            <Button small onClick={() => onWritten(item.group)}>
              {t("written.goTo")}
            </Button>
          )}
          {item.source && (
            <Link className="btn sm plain" href={talkHref(item.source)}>
              {t("seeTalk")}
            </Link>
          )}
          {lighter && item.can_edit && item.carry !== "none" && item.carry !== "always" && (
            <Button small kind="plain" disabled={busy} onClick={() => void lighten()}>
              {t("carryNone")}
            </Button>
          )}
          {!quick && item.can_remove && (
            <Button small kind="plain" disabled={busy} onClick={() => void remove()}>
              {t("remove")}
            </Button>
          )}
        </div>
      )}
      {notice && <Banner>{notice}</Banner>}
      <Failure message={trouble} />
    </div>
  );
}
