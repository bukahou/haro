"use client";

// 清单里的一件：盯什么、现在的值、从什么变成什么、多久看一次、到哪天；停了的写状态和原因。字都是服务端写好的，点了进详情。
import clsx from "clsx";
import { ChevronRight } from "lucide-react";
import { useTranslations } from "next-intl";
import Link from "next/link";

import type { Watch } from "@/api/generated/model";
import { Ico, Tag, type TagTone } from "@/components/ui";

import { changeOf, iconOfKind } from "./kinds";

const stateTones: Record<string, TagTone> = { watching: "accent", budget_used: "warn", unreadable: "danger", blocked: "danger", done: "accent" };

export const StateTag = ({ watch }: { watch: Watch }) => <Tag tone={stateTones[watch.state] ?? "neutral"}>{watch.state_label}</Tag>;

export function WatchRow({ watch }: { watch: Watch }) {
  const t = useTranslations("watches");
  const change = changeOf(watch.kind, watch.change_label);
  const note = watch.state_note ?? watch.last_problem;
  return (
    <Link href={`/me/watches/${watch.watch_id}`} className="row watch-row">
      <Ico icon={iconOfKind(watch.kind)} tone={watch.can_pause ? "accent" : "neutral"} />
      <span className="grow">
        <span className="between" style={{ alignItems: "flex-start" }}>
          <span className="b two-lines">{watch.what}</span>
          {watch.state !== "watching" && <StateTag watch={watch} />}
        </span>
        <span className="two-lines">{watch.value ?? <span className="mut">{t("noValue")}</span>}</span>
        {change && <span className="sub two-lines">{change}</span>}
        {note && <span className={clsx(watch.state === "done" ? "sub" : "wrn text-[13px]", "two-lines")}>{note}</span>}
        <span className="cap block">
          <span className="ell block">{watch.target_label}</span>
          {watch.every_label} · {watch.until_label}
        </span>
      </span>
      <span className="chev">
        <ChevronRight size={18} aria-hidden />
      </span>
    </Link>
  );
}
