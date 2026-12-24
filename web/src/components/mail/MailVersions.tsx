"use client";

// 改过几版的邮件：往前翻着看以前写的（只能看），最后一版是现在的。以前的几版点了才去读。
import { ChevronLeft, ChevronRight } from "lucide-react";
import { useTranslations } from "next-intl";
import { useState } from "react";

import { getMail } from "@/api/generated/mails/mails";
import type { Mail } from "@/api/generated/model";
import { problemMessage } from "@/api/problem";
import { Spinner } from "@/components/ui";

// latest：现在的那一版；shown：正在看的；onShow：翻到了哪一版
export function MailVersions({ latest, shown, onShow }: { latest: Mail; shown: Mail; onShow: (mail: Mail) => void }) {
  const t = useTranslations("mails.versions");
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const turnTo = async (version: number) => {
    setError(null);
    if (version === latest.version) return onShow(latest);
    setLoading(true);
    try {
      onShow(await getMail(latest.mail_id, { version }));
    } catch (failure) {
      setError(problemMessage(failure));
    } finally {
      setLoading(false);
    }
  };
  return (
    <div>
      <div className="pager" role="group" aria-label={t("title")}>
        <button type="button" className="icon-btn mut" disabled={loading || shown.version <= 1} onClick={() => void turnTo(shown.version - 1)} aria-label={t("previous")} title={t("previous")}>
          {loading ? <Spinner /> : <ChevronLeft size={18} />}
        </button>
        <span className="num" role="status">
          {t("place", { at: shown.version, total: latest.version })}
        </span>
        <button type="button" className="icon-btn mut" disabled={loading || shown.version >= latest.version} onClick={() => void turnTo(shown.version + 1)} aria-label={t("next")} title={t("next")}>
          <ChevronRight size={18} />
        </button>
      </div>
      {error && (
        <div className="cap dng" role="alert">
          {error}
        </div>
      )}
    </div>
  );
}
