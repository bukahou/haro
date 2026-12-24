"use client";

// 对话里的卡片：派出去的后台调查。派了哪一个写在这一轮的记录里，查到哪一步、结论从调查的接口读。
import { FlaskConical } from "lucide-react";
import { useTranslations } from "next-intl";

import type { ResearchCard } from "@/api/generated/model";
import { ResearchActions, ResearchComparison, ResearchConditions, ResearchProgress, useResearchTask } from "@/components/me/ResearchParts";
import { researchTone } from "@/components/me/researchTone";
import { Button, Spinner, Tag } from "@/components/ui";
import { useChat } from "@/stores/chat";
import { isRunning } from "@/stores/research";

import { aboutResearch } from "./about";
import { Markdown } from "./Markdown";

export function ResearchCardView({ research, conversationId }: { research: ResearchCard; conversationId: string }) {
  const t = useTranslations("chat.research");
  const { task } = useResearchTask(research.task_id); // 一次没读到：先只写问题，过一会儿再读
  return (
    <div className="res-card">
      <div className="between">
        <span className="hstack sub">
          <FlaskConical size={16} aria-hidden />
          {t("title")}
        </span>
        {task ? (
          <span className="hstack">
            {task.depth_label && <Tag>{task.depth_label}</Tag>}
            <Tag tone={researchTone[task.status] ?? "neutral"}>{task.status_label}</Tag>
          </span>
        ) : (
          <Spinner />
        )}
      </div>
      <div className="b">{research.question}</div>
      {task && (
        <>
          <ResearchConditions conditions={task.conditions} />
          <ResearchProgress task={task} />
          <ResearchComparison task={task} />
          {task.conclusion && (
            <div className="ai-msg excerpt two">
              <Markdown text={task.conclusion} />
            </div>
          )}
          {task.stop_reason && <div className="cap">{task.stop_reason}</div>}
          <ResearchActions task={task} follow={() => useChat.getState().askAbout(conversationId, aboutResearch(research))} />
        </>
      )}
      <div>
        <Button small kind="plain" href={`/me/research/${research.task_id}`}>
          {t(task && !isRunning(task) && task.conclusion ? "open" : "details")}
        </Button>
      </div>
    </div>
  );
}
