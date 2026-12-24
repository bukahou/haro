"use client";

import { MessageCircleQuestion } from "lucide-react";
import { useTranslations } from "next-intl";

import { Button } from "@/components/ui";

import { askHref, type AboutKindName } from "./about";

// 日程、账、调查、要办的那一页上的「问 haro」
export function AskHaro({ kind, id, occurrenceStart }: { kind: AboutKindName; id: string | number; occurrenceStart?: string | null }) {
  const t = useTranslations("chat.about");
  return (
    <Button small icon={MessageCircleQuestion} href={askHref(kind, id, occurrenceStart)}>
      {t("ask")}
    </Button>
  );
}
