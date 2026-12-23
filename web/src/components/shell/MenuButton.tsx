"use client";

// 窄屏的页头左边：把侧栏从左边滑出来（宽屏时由 haro.css 藏掉）。侧栏里有红点时它也带一个：侧栏藏着，不打开看不到。
import { Menu } from "lucide-react";
import { useTranslations } from "next-intl";

import { outreachCounts, overdueErasures, useAccount, waitingCount } from "@/stores/account";
import { useUI } from "@/stores/ui";

export function MenuButton() {
  const t = useTranslations("shell");
  const setDrawer = useUI((state) => state.setDrawer);
  const overview = useAccount((state) => state.overview);
  const { unseen, unconfirmed } = outreachCounts(overview);
  const marked = [waitingCount(overview), overdueErasures(overview), unseen, unconfirmed].some((count) => count > 0);
  return (
    <button type="button" className="icon-btn mut menu-btn" onClick={() => setDrawer(true)} aria-label={t("openMenu")} title={t("openMenu")}>
      <Menu size={22} />
      {marked && <span className="badge" aria-hidden />}
    </button>
  );
}
