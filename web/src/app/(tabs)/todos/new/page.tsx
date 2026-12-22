"use client";

// 记一件要办的。
import { useTranslations } from "next-intl";
import { useRouter } from "next/navigation";
import { useState } from "react";

import { createTodo } from "@/api/generated/todos/todos";
import { fieldProblemsOf, problemMessage, problemOf, type FieldProblems } from "@/api/problem";
import { showToast } from "@/components/overlay";
import { emptyDraft, todoInputOf, type TodoDraft } from "@/components/todos/draft";
import { TodoForm } from "@/components/todos/TodoForm";
import { useHomeToday } from "@/components/todos/useHomeToday";
import { Page } from "@/components/ui";
import { useChanges } from "@/stores/changes";

export default function NewTodoPage() {
  const t = useTranslations("todos");
  const router = useRouter();
  const today = useHomeToday();
  const [busy, setBusy] = useState(false);
  const [problems, setProblems] = useState<FieldProblems>({});
  const save = async (draft: TodoDraft) => {
    setBusy(true);
    setProblems({});
    try {
      await createTodo(todoInputOf(draft));
      showToast(t("created"));
      useChanges.getState().announce();
      router.replace("/todos");
    } catch (failure) {
      setProblems(fieldProblemsOf(failure));
      showToast(problemOf(failure) ? problemMessage(failure) : t("createUnsure")); // 没收到回答：可能已经记上了，直接再存会有两件
      setBusy(false);
    }
  };
  return (
    <Page title={t("newTitle")} back="/todos">
      <TodoForm initial={emptyDraft} today={today} busy={busy} problems={problems} onCancel={() => router.push("/todos")} onSave={(draft) => void save(draft)} />
    </Page>
  );
}
