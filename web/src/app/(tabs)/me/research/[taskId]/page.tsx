"use client";

// 一个调查：问题、补的条件、状态和查到哪一步、结论（Markdown）、来源、没查完的原因，能做的事（补条件、取消、接着问）。
import { useTranslations } from "next-intl";
import { useParams } from "next/navigation";

import type { ResearchTask } from "@/api/generated/model";
import { Markdown } from "@/components/chat/Markdown";
import { ResearchActions, ResearchConditions, ResearchProgress, useResearchTask } from "@/components/me/ResearchParts";
import { researchTone } from "@/components/me/researchTone";
import { SourceList, type SourceItem } from "@/components/SourceList";
import { Banner, Card, Failure, Loading, Page, Tag } from "@/components/ui";
import { useTimeFormat } from "@/lib/format";
import { webLink } from "@/lib/webLink";

// 0.29.0 以前的服务端只给网址：标题写网站名
const sourcesOf = (task: ResearchTask): SourceItem[] =>
  task.source_list ?? task.sources.map((address) => ({ title: webLink(address)?.host ?? address, site: "", url: address }));

export default function ResearchTaskPage() {
  const t = useTranslations("research");
  const time = useTimeFormat();
  const taskId = Number(useParams<{ taskId: string }>().taskId);
  const { task, error } = useResearchTask(taskId);
  return (
    <Page title={t("detailTitle")} back="/me/research">
      {!task && !error && <Loading />}
      <Failure message={error} />
      {task && (
        <Card>
          <div className="stack">
            <div className="between items-start">
              <span className="b text-lg">{task.question}</span>
              <span className="hstack">
                {task.depth_label && <Tag>{task.depth_label}</Tag>}
                <Tag tone={researchTone[task.status] ?? "neutral"}>{task.status_label}</Tag>
              </span>
            </div>
            <p className="cap">{time.dateTime(task.created_at)}</p>
            <ResearchConditions conditions={task.conditions} />
            <ResearchProgress task={task} />
            {task.conclusion && (
              <div className="ai-msg">
                <Markdown text={task.conclusion} />
              </div>
            )}
            {task.stop_reason && <Banner tone={task.status === "partial" ? "warn" : "danger"}>{task.stop_reason}</Banner>}
            <SourceList title={t("sources")} sources={sourcesOf(task)} />
            <ResearchActions task={task} follow={`/chat/new?research=${task.task_id}`} />
          </div>
        </Card>
      )}
    </Page>
  );
}
