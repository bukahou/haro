"use client";

// 后台调查：派到后台去查的问题（新的在前），能按字找（问题、补的条件、结论里有的都算，服务端找）；点进去看结论和来源。
import { FlaskConical } from "lucide-react";
import { useTranslations } from "next-intl";
import { useCallback, useState } from "react";

import { listResearchTasks } from "@/api/generated/memory/memory";
import { researchTone } from "@/components/me/researchTone";
import { SearchField } from "@/components/SearchField";
import { Empty, Failure, Group, ListRow, Loading, Page, Tag } from "@/components/ui";
import { useTimeFormat } from "@/lib/format";
import { useApi } from "@/lib/useApi";

export default function ResearchPage() {
  const t = useTranslations("research");
  const time = useTimeFormat();
  const [q, setQ] = useState("");
  const { data, error, loading } = useApi(useCallback(() => listResearchTasks(q ? { q } : undefined), [q]));
  return (
    <Page title={t("title")} back="/me" sub={t("hint")}>
      <SearchField placeholder={t("searchPlaceholder")} onSearch={setQ} />
      {loading && <Loading />}
      <Failure message={error} />
      {data &&
        (data.length ? (
          <Group>
            {data.map((task) => (
              <ListRow
                key={task.task_id}
                href={`/me/research/${task.task_id}`}
                icon={FlaskConical}
                tone={task.status === "done" ? "accent" : "neutral"}
                title={<span className="ell block">{task.question}</span>}
                sub={[time.dateTime(task.created_at), task.previous_task_id && t("isAgain"), task.next_task_id && t("hasNewer")].filter(Boolean).join(" · ")}
                right={
                  <span className="hstack">
                    {task.depth_label && <Tag>{task.depth_label}</Tag>}
                    <Tag tone={researchTone[task.status] ?? "neutral"}>{task.status_label}</Tag>
                  </span>
                }
              />
            ))}
          </Group>
        ) : (
          <Empty icon={FlaskConical}>{q ? t("searchNone", { q }) : t("empty")}</Empty>
        ))}
    </Page>
  );
}
