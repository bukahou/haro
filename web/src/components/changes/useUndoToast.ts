"use client";

// 在网页里删了、改了以后的轻提示，带一个「撤销」。接口不交回改动的编号，点的时候从最近的改动里找。
import { useTranslations } from "next-intl";

import type { ListChangesParams } from "@/api/generated/model";
import { showToast } from "@/components/overlay";
import { latestChange, useChanges } from "@/stores/changes";

export function useUndoToast() {
  const t = useTranslations("changes");
  // filter、itemId：刚动的是哪一类、做了什么、哪一条；undone：撤销成了以后（例如回到那一页）
  return (text: string, filter: ListChangesParams, itemId: string, undone?: () => void) =>
    showToast(text, {
      label: t("step.undo"),
      run: async () => {
        const change = await latestChange(filter, itemId);
        if (!change) return showToast(t("notFound"));
        await useChanges.getState().step(change.change_id, "undo");
        const trouble = useChanges.getState().troubles[change.change_id];
        if (trouble) return showToast(trouble.kind === "problem" ? trouble.message : t(`trouble.${trouble.kind}`));
        showToast(t("undone"));
        undone?.();
      },
    });
}
