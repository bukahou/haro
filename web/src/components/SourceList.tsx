"use client";

// 出处、来源：标题、网站名，网页点了在新窗口打开，后台调查点了打开那个调查。多的先收起来。
import clsx from "clsx";
import { ChevronRight, ExternalLink } from "lucide-react";
import { useTranslations } from "next-intl";
import Link from "next/link";
import { useEffect, useState } from "react";

import { webLink } from "@/lib/webLink";

export interface SourceItem {
  number?: number; // 回答里标的编号；调查的来源没有
  title: string;
  site: string;
  url: string | null;
  research_task_id?: number | null;
}

// 先列几条
const shownAtFirst = 3;

function SourceRow({ source, id }: { source: SourceItem; id?: string }) {
  const link = webLink(source.url);
  const inner = (
    <>
      {source.number !== undefined && <span className="cite num">{source.number}</span>}
      <span className="grow">
        <span className="ell block">{source.title || source.site || link?.host}</span>
        {source.site && source.site !== source.title && <span className="cap ell block">{source.site}</span>}
      </span>
    </>
  );
  if (link) {
    return (
      <a id={id} className="source" href={link.href} target="_blank" rel="noopener noreferrer">
        {inner}
        <ExternalLink size={14} className="mut" aria-hidden />
      </a>
    );
  }
  if (source.research_task_id != null) {
    return (
      <Link id={id} className="source" href={`/me/research/${source.research_task_id}`}>
        {inner}
        <ChevronRight size={16} className="mut" aria-hidden />
      </Link>
    );
  }
  return (
    <div id={id} className="source" tabIndex={-1}>
      {inner}
    </div>
  );
}

// numbered：写不写编号（只列出来看过的、不是逐句引用的不写）。anchor、cited：回答里点了标在句子后面的编号，跳到这里的那一条（收着的先展开）。cited 每点一次是新的一个
export function SourceList({ title, sources, numbered = true, anchor = "", cited = null }: { title: string; sources: SourceItem[]; numbered?: boolean; anchor?: string; cited?: { number: number } | null }) {
  const t = useTranslations("sources");
  const [opened, setOpened] = useState(false);
  const citedBelow = cited !== null && sources.findIndex((source) => source.number === cited.number) >= shownAtFirst;
  const open = opened || citedBelow || sources.length <= shownAtFirst;
  useEffect(() => {
    const row = cited && document.getElementById(`${anchor}-${cited.number}`);
    row?.focus({ preventScroll: true });
    row?.scrollIntoView({ block: "nearest" });
  }, [anchor, cited]);
  if (!sources.length) return null;
  return (
    <section className={clsx("sources", !open && "folded")} aria-label={title}>
      <div className="cap">{title}</div>
      {(open ? sources : sources.slice(0, shownAtFirst)).map((source, index) => (
        <SourceRow key={source.number ?? index} source={numbered ? source : { ...source, number: undefined }} id={source.number === undefined ? undefined : `${anchor}-${source.number}`} />
      ))}
      {!open && (
        <button type="button" className="more" onClick={() => setOpened(true)}>
          {t("all", { count: sources.length })}
        </button>
      )}
    </section>
  );
}
