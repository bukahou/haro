"use client";

// 一排能不能做由服务端说了算的按钮（契约 AnswerAction）：null 的不显示；现在做不了的照样摆着、淡一点，点了在下面写明为什么。
import clsx from "clsx";
import type { LucideIcon } from "lucide-react";
import { useTranslations } from "next-intl";
import { useState } from "react";

import type { AnswerAction } from "@/api/generated/model";
import { Spinner } from "@/components/ui";

export interface OfferedAction {
  key: string;
  offer: AnswerAction | null | undefined;
  label: string;
  icon: LucideIcon;
  busy?: boolean;
  run: () => void;
}

export function OfferedActions({ actions, quiet, before, after }: { actions: OfferedAction[]; quiet?: boolean; before?: React.ReactNode; after?: React.ReactNode }) {
  const t = useTranslations("common");
  const [asked, setAsked] = useState<string | null>(null); // 点了哪个做不了的
  const shown = actions.filter((action) => action.offer);
  const refused = shown.find((action) => action.key === asked && !action.offer?.available);
  if (!shown.length && !before && !after) return null;
  return (
    <>
      <div className={quiet ? "msg-acts" : "card-acts"}>
        {before}
        {shown.map(({ key, offer, label, icon: Icon, busy, run }) => (
          <button
            key={key}
            type="button"
            className={clsx(quiet ? "act" : "btn sm", !offer?.available && "off")}
            aria-disabled={!offer?.available}
            aria-busy={busy}
            disabled={busy}
            onClick={() => (offer?.available ? run() : setAsked(asked === key ? null : key))}
          >
            {busy ? <Spinner /> : <Icon size={16} aria-hidden />}
            {label}
          </button>
        ))}
        {after}
      </div>
      {refused && (
        <p className="cap" role="status">
          {refused.offer?.reason ?? t("notNow")}
        </p>
      )}
    </>
  );
}
