"use client";

// 要办的：没办的（服务端分好组：过期、今天、以后、没有期限）和办完的（?show=done，往前翻）。打勾、重新读在 stores/todos.ts。
import { ListTodo, Plus } from "lucide-react";
import { useTranslations } from "next-intl";
import { useRouter, useSearchParams } from "next/navigation";
import { Suspense, useCallback, useEffect } from "react";

import { TodoRow } from "@/components/todos/TodoRow";
import { Button, Empty, Failure, Group, Loading, Page, SecTitle, Seg, Spinner } from "@/components/ui";
import { useRereading } from "@/lib/rereading";
import { useChanges } from "@/stores/changes";
import { useOutreachSettings } from "@/stores/outreachSettings";
import { useTodos, type TodoView } from "@/stores/todos";

function Todos() {
  const t = useTranslations("todos");
  const router = useRouter();
  const view: TodoView = useSearchParams().get("show") === "done" ? "done" : "open";
  const page = useTodos((state) => state.pages[view]);
  const error = useTodos((state) => state.errors[view]);
  const loadingOlder = useTodos((state) => state.loadingOlder);
  const nagNote = useOutreachSettings((state) => state.settings?.todo_nag_note); // 这个账号实际的（安静时段挪过的）
  const touched = useChanges((changes) => changes.touched); // 打了勾、在对话里改了、撤销了
  const read = useCallback(() => void useTodos.getState().load(view), [view]);
  useEffect(read, [read, touched]);
  useEffect(() => void useOutreachSettings.getState().load(), []);
  useRereading(read);
  return (
    <Page
      title={t("title")}
      sub={nagNote}
      actions={
        <Button small kind="solid" href="/todos/new" icon={Plus}>
          {t("new")}
        </Button>
      }
    >
      <Seg<TodoView>
        value={view}
        onChange={(next) => router.replace(next === "done" ? "/todos?show=done" : "/todos")}
        options={[
          { value: "open", label: t("open") },
          { value: "done", label: t("done") },
        ]}
      />
      {error && (
        <div className="mt-3">
          <Failure message={error} />
        </div>
      )}
      {!page && !error && (
        <div className="mt-3">
          <Loading />
        </div>
      )}
      {page?.groups.map((group) => (
        <div key={group.standing}>
          <SecTitle>
            {group.label} <span className="num">{group.count}</span>
          </SecTitle>
          <Group>
            {group.todos.map((todo) => (
              <TodoRow key={todo.todo_id} todo={todo} />
            ))}
          </Group>
        </div>
      ))}
      {page && !page.groups.length && (
        <div className="mt-3">
          <Empty icon={ListTodo}>{t(view === "done" ? "emptyDone" : "empty")}</Empty>
        </div>
      )}
      {view === "done" && page?.next_before && (
        <div className="mt-3 text-center">
          <Button small kind="plain" disabled={loadingOlder} onClick={() => void useTodos.getState().loadOlder()}>
            {loadingOlder && <Spinner />}
            {t("older")}
          </Button>
        </div>
      )}
    </Page>
  );
}

export default function TodosPage() {
  return (
    <Suspense>
      <Todos />
    </Suspense>
  );
}
