"use client";

// 点一件要办的前面的勾：做成了给一句提示（服务端写好的，带上下一次是哪天）和「撤销」；没做成的说明是服务端给的。
import { useTranslations } from "next-intl";

import type { Todo } from "@/api/generated/model";
import { showToast } from "@/components/overlay";
import { useTodos } from "@/stores/todos";

export function useTodoTick() {
  const t = useTranslations("todos");
  const { tap, reopen } = useTodos.getState();
  // 服务端说不行的（已经办完了、下一次改过了）：列表马上重新读，那一件可能不在了，所以说在提示里。没收到回答的写在那一件下面
  const explain = (todoId: number) => {
    const trouble = useTodos.getState().troubles[String(todoId)]?.trouble;
    if (trouble?.kind === "problem") showToast(trouble.message);
  };
  const undo = async (todoId: number) => {
    if (await reopen(todoId)) return showToast(t("reopened"));
    const kind = useTodos.getState().troubles[String(todoId)]?.trouble.kind;
    if (kind === "unsure" || kind === "notDone") showToast(t(`undoTrouble.${kind}`)); // 那一件多半已经不在列表里了
    else explain(todoId);
  };
  return async (todo: Todo) => {
    const outcome = await tap(todo);
    if (!outcome) return explain(todo.todo_id);
    if (outcome.todo.done_at === null) return showToast(t("reopened"));
    showToast(outcome.message, { label: t("undo"), run: () => undo(todo.todo_id) });
  };
}
