"use client";

// 一件要办的：改、删、问 haro。重复的只改了期限时先问「只这一次 / 以后都改」；办完了的只能改标题和备注。
import { CircleCheck, Trash2 } from "lucide-react";
import { useTranslations } from "next-intl";
import { useParams, useRouter } from "next/navigation";
import { useCallback, useState } from "react";

import type { Todo } from "@/api/generated/model";
import { deleteTodo, getTodo, updateTodo } from "@/api/generated/todos/todos";
import { fieldProblemsOf, problemMessage, type FieldProblems } from "@/api/problem";
import { useUndoToast } from "@/components/changes/useUndoToast";
import { AskHaro } from "@/components/chat/AskHaro";
import { confirmDialog, openDialog, showToast } from "@/components/overlay";
import { allowedDraft, asksDueScope, draftOfTodo, todoPatchOf, type DueScope, type TodoDraft } from "@/components/todos/draft";
import { TodoForm } from "@/components/todos/TodoForm";
import { useHomeToday } from "@/components/todos/useHomeToday";
import { Banner, Button, Failure, Loading, Page } from "@/components/ui";
import { useApi } from "@/lib/useApi";
import { useChanges } from "@/stores/changes";

function TodoEditor({ todo, reload }: { todo: Todo; reload: () => Promise<boolean> }) {
  const t = useTranslations("todos");
  const common = useTranslations("common");
  const router = useRouter();
  const today = useHomeToday();
  const showWithUndo = useUndoToast();
  const [original] = useState(() => draftOfTodo(todo)); // 打开时的样子：只交和它不一样的几项
  const [busy, setBusy] = useState(false);
  const [problems, setProblems] = useState<FieldProblems>({});

  const save = async (draft: TodoDraft, scope?: DueScope) => {
    const patch = todoPatchOf(original, draft, scope);
    if (!patch) return router.push("/todos");
    setBusy(true);
    setProblems({});
    try {
      await updateTodo(todo.todo_id, patch);
      showToast(common("saved"));
      useChanges.getState().announce();
      router.push("/todos");
    } catch (failure) {
      setProblems(fieldProblemsOf(failure));
      showToast(problemMessage(failure));
      setBusy(false);
      void reload(); // 之间在别处打了勾、删了：上面写的跟着变
    }
  };
  const askScope = (draft: TodoDraft) =>
    openDialog({
      title: t("dueScope.title"),
      stacked: true,
      body: t("dueScope.body", { title: todo.title, repeat: todo.repeat_label ?? "" }),
      buttons: [
        { label: t("dueScope.once"), run: () => void save(draft, "once") },
        { label: t("dueScope.onwards"), run: () => void save(draft, "onwards") },
        { label: common("cancel"), kind: "plain" },
      ],
    });
  const remove = async () => {
    await deleteTodo(todo.todo_id);
    showWithUndo(t("deleted"), { kind: ["todo"], action: ["deleted"] }, String(todo.todo_id));
    useChanges.getState().announce();
    router.replace("/todos");
  };
  return (
    <>
      {todo.done_label && (
        <div className="mb-3">
          <Banner tone="accent" icon={CircleCheck}>
            {todo.done_label}
            <div>{t("doneLocked")}</div>
          </Banner>
        </div>
      )}
      <TodoForm
        initial={original}
        todo={todo}
        today={today}
        busy={busy}
        problems={problems}
        onCancel={() => router.push("/todos")}
        onSave={(filled) => {
          const draft = allowedDraft(original, filled, todo.done_at !== null);
          if (asksDueScope(original, draft)) askScope(draft);
          else void save(draft);
        }}
      />
      <div className="actions">
        <Button
          kind="danger"
          icon={Trash2}
          onClick={() =>
            confirmDialog({
              title: t("deleteTitle"),
              body: t(todo.rrule === null ? "deleteBody" : "deleteBodyRepeating", { title: todo.title }),
              confirm: common("delete"),
              cancel: common("cancel"),
              run: remove,
            })
          }
        >
          {common("delete")}
        </Button>
      </div>
    </>
  );
}

export default function TodoPage() {
  const t = useTranslations("todos");
  const { todoId } = useParams<{ todoId: string }>();
  const { data, error, loading, reload } = useApi(useCallback(() => getTodo(Number(todoId)), [todoId]));
  return (
    <Page title={t("editTitle")} back="/todos" actions={data && <AskHaro kind="todo" id={data.todo_id} />}>
      {loading && <Loading />}
      {!data && <Failure message={error} />}
      {data && <TodoEditor todo={data} reload={reload} />}
    </Page>
  );
}
