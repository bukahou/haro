"use client";

// 去「要办的」的一行：今天到期几件、过期几件、一共几件（概览里的数）。「我的」和日历上用。
import { ListTodo } from "lucide-react";
import { useTranslations } from "next-intl";

import type { OverviewTodos } from "@/api/generated/model";
import { ListRow } from "@/components/ui";

export function TodosEntry({ counts }: { counts: NonNullable<OverviewTodos> }) {
  const t = useTranslations();
  return <ListRow href="/todos" icon={ListTodo} title={t("tabs.todos")} sub={t("todos.counts", { open: counts.open, today: counts.today, overdue: counts.overdue })} />;
}
