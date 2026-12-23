"use client";

// 看过的一次：什么时候、看到什么、有没有变、依据的那一行、去原网页；没看成的写原因。
import { ExternalLink } from "lucide-react";
import { useTranslations } from "next-intl";

import type { WatchCheck } from "@/api/generated/model";
import { LongText } from "@/components/changes/parts";
import { Tag } from "@/components/ui";
import { useTimeFormat } from "@/lib/format";
import { webLink } from "@/lib/webLink";

import { changeOf, isArrival } from "./kinds";

export function CheckRow({ check, kind }: { check: WatchCheck; kind: string }) {
  const t = useTranslations("watches.check");
  const time = useTimeFormat();
  const link = webLink(check.url);
  const change = changeOf(kind, check.change_label);
  return (
    <div className="row check-row">
      <span className="cap num check-time">{time.moment(check.at)}</span>
      <div className="grow stack" style={{ gap: 4 }}>
        {check.problem ? (
          <span className="mut">{t("problem", { why: check.problem })}</span>
        ) : (
          <div className="wrap items-center">
            <span className={check.changed ? "b" : undefined}>
              <LongText text={check.value ?? t("nothing")} />
            </span>
            {check.changed && <Tag tone="accent">{t(isArrival(kind) ? "arrived" : "changed")}</Tag>}
          </div>
        )}
        {change && (
          <span className="sub">
            <LongText text={change} />
          </span>
        )}
        {check.note && (
          <span className="text-sm">
            <LongText text={check.note} />
          </span>
        )}
        {check.evidence && check.evidence !== check.value && (
          <blockquote className="evidence">
            <LongText text={check.evidence} />
          </blockquote>
        )}
        {link && (
          <a className="sec-link check-link" href={link.href} target="_blank" rel="noopener noreferrer">
            <ExternalLink size={14} aria-hidden />
            {t(kind === "mail" ? "openMail" : "openPage")}
          </a>
        )}
      </div>
    </div>
  );
}
