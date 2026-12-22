"use client";

// 现在用不了的几块（它的库打不开，服务端只关掉了它）；平常没有。以后加的、这个版本不认识的忽略。「我的」和「最近的改动」共用。
import { useTranslations } from "next-intl";

import type { UnavailableFeature } from "@/api/generated/model";
import { Banner } from "@/components/ui";

export function UnavailableNotice({ features }: { features: UnavailableFeature[] }) {
  const t = useTranslations("me.unavailable");
  const names = features.filter((feature) => t.has(`names.${feature}`)).map((feature) => t(`names.${feature}`));
  if (!names.length) return null;
  return (
    <div className="mt-3">
      <Banner>{t("notice", { names: names.join(t("separator")) })}</Banner>
    </div>
  );
}
