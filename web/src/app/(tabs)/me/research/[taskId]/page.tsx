"use client";

// 一个调查：问题、补的条件、状态和查到哪一步、和上次比变了什么、结论（Markdown）、来源、没查完的原因，能做的事（补条件、取消、再查一次、分享、问 haro）。
// 再查过的，旧的和新的两边都能点过去。
import { History } from "lucide-react";
import { useTranslations } from "next-intl";
import Link from "next/link";
import { useParams, useRouter } from "next/navigation";

import type { ResearchTask } from "@/api/generated/model";
import { AskHaro } from "@/components/chat/AskHaro";
import { Markdown } from "@/components/chat/Markdown";
import { ResearchActions, ResearchComparison, ResearchConditions, ResearchProgress, useResearchTask } from "@/components/me/ResearchParts";
import { researchTone } from "@/components/me/researchTone";
import { SourceList, type SourceItem } from "@/components/SourceList";
import { Banner, Button, Card, Failure, Loading, Page, Tag } from "@/components/ui";
import { useTimeFormat } from "@/lib/format";
import { webLink } from "@/lib/webLink";

// 0.29.0 以前的服务端只给网址：标题写网站名
const sourcesOf = (task: ResearchTask): SourceItem[] =>
  task.source_list ?? task.sources.map((address) => ({ title: webLink(address)?.host ?? address, site: "", url: address }));

export default function ResearchTaskPage() {
  const t = useTranslations("research");
  const time = useTimeFormat();
  const router = useRouter();
  const taskId = Number(useParams<{ taskId: string }>().taskId);
  const { task, error } = useResearchTask(taskId);
  return (
    <Page title={t("detailTitle")} back="/me/research" actions={task && <AskHaro kind="research" id={task.task_id} />}>
      {!task && !error && <Loading />}
      <Failure message={error} />
      {task?.next_task_id && (
        <div className="mb-3">
          <Banner tone="accent" icon={History}>
            <div className="between flex-wrap">
              <span>{t("newer")}</span>
              <Button small href={`/me/research/${task.next_task_id}`}>
                {t("seeNewer")}
              </Button>
            </div>
          </Banner>
        </div>
      )}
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
            <ResearchComparison task={task} />
            {task.previous_task_id && (
              <Link className="more see-previous" href={`/me/research/${task.previous_task_id}`}>
                <History size={14} aria-hidden />
                {t("seePrevious")}
              </Link>
            )}
            {task.conclusion && (
              <div className="ai-msg">
                <Markdown text={task.conclusion} />
              </div>
            )}
            {task.stop_reason && <Banner tone={task.status === "partial" ? "warn" : "danger"}>{task.stop_reason}</Banner>}
            <SourceList title={t("sources")} sources={sourcesOf(task)} />
            <ResearchActions task={task} onAgain={(created) => router.push(`/me/research/${created}`)} />
          </div>
        </Card>
      )}
    </Page>
  );
}
