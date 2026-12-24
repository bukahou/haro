"use client";

// 一条「haro 找你」：哪一类、什么时候、说了什么（来信的发件人、标题，服务说的事现在怎样了，只在这里给他看，不在说的那句里）、有没有人应，点了去哪。主对话里和「找你的」那一页用的是同一张卡片。
// 名字、状态、能不能点「知道了」都照服务端给的；不认识的种类、状态照样显示，不认识要去的地方就没有那个按钮。
import { AlarmClock, Bell, Eye, FlaskConical, ListTodo, Newspaper, PackageOpen, Receipt, Server, type LucideIcon } from "lucide-react";
import { useTranslations } from "next-intl";
import { useRef, useState } from "react";

import type { Outreach } from "@/api/generated/model";
import { Button, Spinner, Tag, type TagTone } from "@/components/ui";
import { useTimeFormat } from "@/lib/format";
import { useSeen } from "@/lib/useSeen";
import { useOutreach } from "@/stores/outreach";

import { openingOf, turnAnchor, turnHref } from "./target";

const kindIcons: Record<string, LucideIcon> = { reminder: AlarmClock, todo: ListTodo, research: FlaskConical, briefing: Newspaper, watch: Eye, ledger: Receipt, export: PackageOpen, service: Server };
const answerTones: Record<string, TagTone> = { waiting: "warn", unconfirmed: "danger", acknowledged: "neutral" };

interface OutreachCardProps {
  outreach: Outreach;
  text: string;
  seq?: number; // 主对话里的第几轮
  listed?: boolean; // 在「找你的」那一页：给「在对话里看」
  leaveTo?: string; // 应过以后这张卡片就不在这里了的（最上面那几条）：焦点放到哪（元素的 id）
}

export function OutreachCard({ outreach: given, text, seq, listed, leaveTo }: OutreachCardProps) {
  const t = useTranslations("outreach");
  const time = useTimeFormat();
  const id = given.outreach_id;
  const outreach = useOutreach((state) => state.known[id]?.outreach) ?? given;
  const acting = useOutreach((state) => state.acting[id] ?? false);
  const trouble = useOutreach((state) => state.troubles[id]);
  const [isNew] = useState(!outreach.seen); // 这次打开以前没看过的：看的时候一直标着，下次来就没有了
  const box = useRef<HTMLDivElement>(null);
  useSeen(box, id, outreach.seen, useOutreach.getState().saw);
  const acknowledge = async () => {
    await useOutreach.getState().acknowledge(id);
    requestAnimationFrame(() => {
      if (document.activeElement !== document.body) return;
      (box.current ?? document.getElementById(leaveTo ?? ""))?.focus({ preventScroll: true }); // 按钮没了：焦点留在这张卡片上，卡片也不在这里了就放到清单上
    });
  };
  const Icon = kindIcons[outreach.kind] ?? Bell;
  const opening = openingOf(outreach.target); // 简报只打得开今天的：以前某一天的，服务端不给是哪一份（主对话隔一分钟重新读，过了零点也会变）
  return (
    <div className="res-card outreach" ref={box} tabIndex={-1} role="group" aria-label={outreach.kind_label} id={!listed && seq ? turnAnchor(seq) : undefined}>
      <div className="between">
        <span className="hstack sub">
          <Icon size={16} aria-hidden />
          {outreach.kind_label}
          {isNew && <Tag tone="accent">{t("new")}</Tag>}
        </span>
        <span className="cap num shrink-0">{time.moment(outreach.at)}</span>
      </div>
      {text && <div className="said">{text}</div>}
      {!!outreach.owner_lines?.length && (
        <ul className="notes">
          {outreach.owner_lines.map((line, index) => (
            <li key={index}>{line}</li>
          ))}
        </ul>
      )}
      {outreach.answer_label && (
        <div className="wrap items-center">
          <Tag tone={answerTones[outreach.answer ?? ""] ?? "neutral"}>{outreach.answer_label}</Tag>
          {outreach.said_again_at && <span className="cap num">{t("saidAgain", { time: time.moment(outreach.said_again_at) })}</span>}
        </div>
      )}
      {(outreach.can_acknowledge || opening || listed) && (
        <div className="card-acts">
          {outreach.can_acknowledge && (
            <Button small disabled={acting} onClick={() => void acknowledge()}>
              {acting && <Spinner />}
              {t("acknowledge")}
            </Button>
          )}
          {opening && (
            <Button small kind="plain" href={opening.href}>
              {t(`open.${opening.name}`)}
            </Button>
          )}
          {listed && seq && (
            <Button small kind="plain" href={turnHref(seq)}>
              {t("inChat")}
            </Button>
          )}
        </div>
      )}
      {trouble && (
        <div className="step-note" role="alert">
          {trouble}
        </div>
      )}
    </div>
  );
}
