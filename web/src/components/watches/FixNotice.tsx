"use client";

// 要主人先弄好的：写明原因（服务端写好的），给去那一页的按钮。
import { useTranslations } from "next-intl";

import { Banner, Button } from "@/components/ui";

import { fixPageOf } from "./kinds";

export function FixNotice({ note, screen }: { note: string | null; screen: string | null | undefined }) {
  const t = useTranslations("watches.fix");
  const page = fixPageOf(screen);
  if (!note && !page) return null;
  return (
    <Banner>
      {note}
      {page && (
        <div className="mt-2">
          <Button small href={page.href}>
            {t(page.screen)}
          </Button>
        </div>
      )}
    </Banner>
  );
}
