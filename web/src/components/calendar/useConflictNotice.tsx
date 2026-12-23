"use client";

// 日程存好以后，和别的安排时间撞了就说一声。存的接口只交回日程，和哪些撞了记在这次改动里。
import { useTranslations } from "next-intl";

import type { CalendarEvent } from "@/api/generated/model";
import { openDialog } from "@/components/overlay";
import { latestChange } from "@/stores/changes";

export function useConflictNotice() {
  const t = useTranslations("calendar.conflict");
  return async (saved: CalendarEvent) => {
    const change = await latestChange({ kind: ["event"] }, saved.event_id).catch(() => null); // 只是提醒一声：读不到就不说，日程已经存好了
    if (!change?.conflicts?.length) return;
    openDialog({
      title: t("title"),
      body: (
        <>
          {change.conflicts_note}
          {change.conflicts.map((conflict) => (
            <div key={`${conflict.event_id}:${conflict.start}`} className="text-ink">
              {conflict.text}
            </div>
          ))}
        </>
      ),
      buttons: [{ label: t("ok"), kind: "solid" }],
    });
  };
}
