"use client";

// 分享一个调查的结论（在确认框里）：服务端写好一份（标题、结论、出处，去掉了说到主人的地方），先给主人看、能改，再交给系统的分享；没有系统分享的复制。
// 没能去掉的，服务端写的提醒摆在最上面。
import { Copy, Share2 } from "lucide-react";
import { useTranslations } from "next-intl";
import { useCallback, useState } from "react";

import { writeResearchShare } from "@/api/research";
import { closeDialog, showToast } from "@/components/overlay";
import { Banner, Button, Failure, Spinner } from "@/components/ui";
import { useApi } from "@/lib/useApi";

export function ShareConclusion({ taskId }: { taskId: number }) {
  const t = useTranslations("research.share");
  const common = useTranslations("common");
  const { data, error, loading, reload } = useApi(useCallback(() => writeResearchShare(taskId), [taskId]));
  const [edited, setEdited] = useState<string | null>(null);
  const [retrying, setRetrying] = useState(false);
  const [trouble, setTrouble] = useState<string | null>(null);
  const text = edited ?? data?.text ?? "";
  const canShare = typeof navigator.share === "function";
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(text);
    } catch {
      return setTrouble(common("copyFailed"));
    }
    closeDialog();
    showToast(common("copied"));
  };
  const share = async () => {
    setTrouble(null);
    try {
      await navigator.share({ title: data?.title, text });
      closeDialog();
    } catch (failure) {
      if (!(failure instanceof DOMException && failure.name === "AbortError")) setTrouble(t("failed")); // AbortError：他自己关掉了
    }
  };
  const retry = async () => {
    setRetrying(true);
    await reload();
    setRetrying(false);
  };
  return (
    <div className="stack">
      {(loading || retrying) && (
        <div className="tool" role="status">
          <Spinner />
          {t("writing")}
        </div>
      )}
      {!data && !retrying && <Failure message={error} />}
      {data && (
        <>
          {data.note && <Banner>{data.note}</Banner>}
          <textarea className="input share-text" value={text} onChange={(event) => setEdited(event.target.value)} aria-label={t("text")} />
          <p className="cap">{t("hint")}</p>
        </>
      )}
      <Failure message={trouble} />
      <div className="row-btns">
        <Button small kind="plain" onClick={closeDialog}>
          {common("cancel")}
        </Button>
        {!data && error && !retrying && (
          <Button small onClick={() => void retry()}>
            {t("retry")}
          </Button>
        )}
        {data && (
          <Button small kind={canShare ? "outline" : "solid"} icon={Copy} disabled={!text.trim()} onClick={() => void copy()}>
            {common("copy")}
          </Button>
        )}
        {data && canShare && (
          <Button small kind="solid" icon={Share2} disabled={!text.trim()} onClick={() => void share()}>
            {t("send")}
          </Button>
        )}
      </div>
    </div>
  );
}
