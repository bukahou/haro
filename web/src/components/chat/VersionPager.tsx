"use client";

// 一轮有几份回答时的「‹ 2 / 3 ›」：最后一份是现在的，往前翻是换掉了的。以前的几份点了才去读。
import { ChevronLeft, ChevronRight } from "lucide-react";
import { useTranslations } from "next-intl";
import { useLayoutEffect, useRef, useState } from "react";

import { knownBlocks } from "@/api/blocks";
import { listTurnVersions } from "@/api/generated/conversations/conversations";
import type { TurnVersion } from "@/api/generated/model";
import { problemMessage } from "@/api/problem";
import { Spinner } from "@/components/ui";

// count：留着几份以前的（契约 Turn.versions）；onShow：翻到了哪一份，null = 现在的
export function VersionPager({ conversationId, seq, count, onShow }: { conversationId: string; seq: number; count: number; onShow: (version: TurnVersion | null) => void }) {
  const t = useTranslations("chat.versions");
  const [versions, setVersions] = useState<TurnVersion[] | null>(null);
  const [place, setPlace] = useState<number | null>(null); // 第几份（0 起）；null = 现在的
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const row = useRef<HTMLDivElement>(null);
  const heldTop = useRef<number | null>(null);

  // 几份长短不一样：翻过去以后按钮还在手指下面
  useLayoutEffect(() => {
    if (heldTop.current === null || !row.current) return;
    const scroller = row.current.closest(".msgs");
    if (scroller) scroller.scrollTop += row.current.getBoundingClientRect().top - heldTop.current;
    heldTop.current = null;
  }, [place]);

  const old = versions?.length ?? count;
  const at = place ?? old;
  const turnTo = async (step: 1 | -1) => {
    let list = versions;
    if (!list) {
      setLoading(true);
      setError(null);
      try {
        list = (await listTurnVersions(conversationId, seq, { blocks: knownBlocks })).versions;
        setVersions(list);
      } catch (failure) {
        setError(problemMessage(failure));
        return;
      } finally {
        setLoading(false);
      }
    }
    const next = Math.min(Math.max((place ?? list.length) + step, 0), list.length);
    heldTop.current = row.current?.getBoundingClientRect().top ?? null;
    setPlace(next === list.length ? null : next);
    onShow(list[next] ?? null);
  };
  if (old === 0) return null; // 读回来一份都没有了
  return (
    <>
      <div className="pager" ref={row} role="group" aria-label={t("title")}>
        <button type="button" className="icon-btn mut" disabled={loading || at === 0} onClick={() => void turnTo(-1)} aria-label={t("previous")} title={t("previous")}>
          {loading ? <Spinner /> : <ChevronLeft size={18} />}
        </button>
        <span className="num">{t("place", { at: at + 1, total: old + 1 })}</span>
        <button type="button" className="icon-btn mut" disabled={loading || at === old} onClick={() => void turnTo(1)} aria-label={t("next")} title={t("next")}>
          <ChevronRight size={18} />
        </button>
      </div>
      {error && (
        <span className="cap dng" role="alert">
          {t("failed", { message: error })}
        </span>
      )}
    </>
  );
}
