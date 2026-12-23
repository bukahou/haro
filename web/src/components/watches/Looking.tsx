"use client";

// 服务端正在当场去看：写明在做什么、等了多久、能取消。离开这一页也接着看（stores/watches.ts）。
import { useTranslations } from "next-intl";
import { useEffect, useRef, useState } from "react";

import { Button, Spinner } from "@/components/ui";
import { webLink } from "@/lib/webLink";
import type { Attempt } from "@/stores/watches";

import type { WatchDraft } from "./draft";
import { formKinds } from "./kinds";

const slowAfterSeconds = 12;

function useSecondsSince(startedAt: number): number {
  const [now, setNow] = useState(startedAt);
  useEffect(() => {
    const tick = () => setNow(Date.now());
    tick();
    const timer = setInterval(tick, 1000);
    return () => clearInterval(timer);
  }, [startedAt]);
  return Math.max(0, Math.floor((now - startedAt) / 1000));
}

export function useLookingText() {
  const t = useTranslations("watches.looking");
  return (draft: WatchDraft) => {
    const where = { page: webLink(draft.url.includes("://") ? draft.url : `https://${draft.url}`)?.host ?? draft.url, topic: draft.search, weather: draft.weather.place, mail: "" }[draft.kind] ?? "";
    return formKinds.includes(draft.kind) ? t(draft.kind === "weather" && !where ? "weatherHome" : draft.kind, { where }) : t("other");
  };
}

export function Looking({ attempt, onCancel }: { attempt: Attempt; onCancel: () => void }) {
  const t = useTranslations("watches.looking");
  const text = useLookingText();
  const seconds = useSecondsSince(attempt.startedAt);
  const box = useRef<HTMLDivElement>(null);
  useEffect(() => box.current?.focus(), []); // 表单换成了这一张：焦点跟过来
  return (
    <div className="card looking" ref={box} tabIndex={-1}>
      <Spinner large />
      <div role="status">
        <p className="b">{attempt.settling ? t(attempt.settling) : text(attempt.draft)}</p>
        {!attempt.settling && <p className="sub">{t(seconds < slowAfterSeconds ? "usual" : "slow")}</p>}
      </div>
      <p className="cap num" aria-hidden>
        {t("waited", { seconds })}
      </p>
      <Button kind="plain" disabled={attempt.settling !== null} onClick={onCancel}>
        {t("cancel")}
      </Button>
    </div>
  );
}
