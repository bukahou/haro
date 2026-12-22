"use client";

// 这一页画不出来时：侧栏留着，说明出错了，可以再试或者回到聊天。
import { useTranslations } from "next-intl";

import { Button, Page } from "@/components/ui";

export default function PageError({ reset }: { error: Error; reset: () => void }) {
  const t = useTranslations("crash");
  return (
    <Page title={t("title")}>
      <p className="sub">{t("body")}</p>
      <div className="actions">
        <Button kind="solid" onClick={reset}>
          {t("retry")}
        </Button>
        <Button href="/chat">{t("home")}</Button>
      </div>
    </Page>
  );
}
