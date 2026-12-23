"use client";

// 要办的一行：前面的勾（点了马上变，等服务端回答时先画上），标题、期限、怎么重复、备注的开头；点标题进去改。
// 期限怎么说、过没过期、那个勾能不能点都是服务端给的。
import clsx from "clsx";
import { Check, Repeat } from "lucide-react";
import { useTranslations } from "next-intl";
import Link from "next/link";

import type { Todo } from "@/api/generated/model";
import { StepNote } from "@/components/changes/parts";
import { useTodos } from "@/stores/todos";

import { useTodoTick } from "./useTodoTick";

export function TodoRow({ todo }: { todo: Todo }) {
  const t = useTranslations("todos");
  const key = String(todo.todo_id);
  const acting = useTodos((state) => state.acting[key]);
  const trouble = useTodos((state) => state.troubles[key]?.trouble);
  const tick = useTodoTick();
  const ticked = acting ? acting === "complete" : todo.done_at !== null;
  const overdue = todo.standing === "overdue";
  return (
    <div className={clsx("row todo-row", ticked && "ticked")}>
      <button
        type="button"
        className="tick"
        role="checkbox"
        aria-checked={ticked}
        aria-label={t("tickLabel", { title: todo.title })}
        aria-busy={!!acting}
        disabled={!todo.can_toggle}
        onClick={() => void tick(todo)}
      >
        <span className="circle">
          <Check size={16} strokeWidth={3} aria-hidden />
        </span>
      </button>
      <div className="grow">
        <Link href={`/todos/${todo.todo_id}`} className="todo-link">
          <span className="t">{todo.title}</span>
          <span className="todo-when">
            {todo.done_label ?? (
              <>
                {todo.due_label && <span className={overdue ? "dng" : undefined}>{todo.due_label}</span>}
                {overdue && todo.due_date_label && <span>{todo.due_date_label}</span>}
              </>
            )}
            {todo.repeat_label && (
              <span className="hstack" style={{ gap: 4 }}>
                <Repeat size={12} className="shrink-0" aria-label={t("repeats")} />
                {todo.repeat_label}
              </span>
            )}
          </span>
          {todo.notes && <span className="sub excerpt">{todo.notes}</span>}
        </Link>
        {todo.toggle_note && <div className="cap">{todo.toggle_note}</div>}
        <StepNote trouble={trouble?.kind === "problem" ? undefined : trouble} onRecheck={() => void useTodos.getState().recheck(todo.todo_id)} />
      </div>
    </div>
  );
}
