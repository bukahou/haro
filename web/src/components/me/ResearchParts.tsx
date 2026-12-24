"use client";

// 一个后台调查的几块，对话里的卡片和「调查」那一页共用：查到哪一步、大约多久多少钱、补了哪些条件、和上次比变了什么、能做的事（补一句条件、换成仔细查或普通的查、取消、接着问；
// 那一页上还有再查一次、分享结论）。
import { ListPlus, MessageCircleQuestion, RotateCw, SearchCheck, Share2, X } from "lucide-react";
import { useTranslations } from "next-intl";
import { useEffect, useState } from "react";

import type { ResearchTask } from "@/api/generated/model";
import { StepNote } from "@/components/changes/parts";
import { OfferedActions } from "@/components/OfferedActions";
import { confirmDialog, openDialog, showToast } from "@/components/overlay";
import { Button, Spinner } from "@/components/ui";
import { isPlainEnter } from "@/lib/enterKey";
import { useClientConfig } from "@/stores/clientConfig";
import { isRunning, useResearch, watchResearch } from "@/stores/research";

import { ShareConclusion } from "./ShareConclusion";

// useResearchTask 读一个调查，还在查的开着时自己更新
export function useResearchTask(taskId: number): { task: ResearchTask | null; error: string | null } {
  const task = useResearch((state) => state.tasks[String(taskId)]?.task ?? null);
  const error = useResearch((state) => state.errors[String(taskId)] ?? null);
  useEffect(() => watchResearch(taskId), [taskId]);
  return { task, error };
}

export function ResearchProgress({ task }: { task: ResearchTask }) {
  const t = useTranslations("research");
  if (!isRunning(task)) return null;
  return (
    <>
      <div className="tool" role="status">
        <Spinner />
        {task.progress?.label ?? t("running")}
      </div>
      {task.estimate && <p className="cap">{task.estimate}</p>}
    </>
  );
}

export function ResearchConditions({ conditions }: { conditions: string[] | undefined }) {
  const t = useTranslations("research");
  if (!conditions?.length) return null;
  return (
    <div className="sub">
      <div className="cap">{t("conditions")}</div>
      <ul className="conditions">
        {conditions.map((condition, index) => (
          <li key={index}>{condition}</li>
        ))}
      </ul>
    </div>
  );
}

// 和上一次比变了什么：写的都是服务端给的
export function ResearchComparison({ task }: { task: ResearchTask }) {
  const { comparison } = task;
  if (!comparison) return null;
  return (
    <section className="compared-with" aria-label={comparison.title}>
      <div className="b">{comparison.title}</div>
      {comparison.changes.length > 0 && (
        <ul className="conditions">
          {comparison.changes.map((change, index) => (
            <li key={index}>{change}</li>
          ))}
        </ul>
      )}
      {comparison.note && <div>{comparison.note}</div>}
    </section>
  );
}

function ConditionForm({ task, onClose }: { task: ResearchTask; onClose: () => void }) {
  const t = useTranslations("research");
  const maxChars = useClientConfig((state) => state.config?.limits.research_condition_max_chars);
  const busy = useResearch((state) => state.acting[String(task.task_id)] === "condition");
  const [text, setText] = useState("");
  const offer = task.add_condition;
  const submit = async () => {
    const condition = text.trim();
    if (!condition || busy || !offer?.available) return;
    if (!(await useResearch.getState().addCondition(task.task_id, condition))) return; // 没加上：字留着，下面写着原因
    showToast(t("conditionAdded"));
    onClose();
  };
  return (
    <div className="condition-form">
      <input
        className="input"
        autoFocus
        value={text}
        maxLength={maxChars}
        placeholder={t("conditionPlaceholder")}
        aria-label={t("addCondition")}
        onChange={(event) => setText(event.target.value)}
        onKeyDown={(event) => isPlainEnter(event) && void submit()}
      />
      <Button small onClick={() => void submit()} disabled={busy || !text.trim() || !offer?.available}>
        {busy && <Spinner />}
        {t("add")}
      </Button>
      <Button small kind="plain" onClick={onClose}>
        {t("notNow")}
      </Button>
      <p className="cap basis-full">{offer && !offer.available ? offer.reason : t("conditionHint")}</p>
    </div>
  );
}

// follow：对话里的卡片上「接着问」（带着它接在这条对话的输入框）；onAgain：「调查」那一页上再查一次，派好了去新的那一个，也能分享结论
export function ResearchActions({ task, follow, onAgain }: { task: ResearchTask; follow?: () => void; onAgain?: (taskId: number) => void }) {
  const t = useTranslations("research");
  const key = String(task.task_id);
  const acting = useResearch((state) => state.acting[key]);
  const trouble = useResearch((state) => state.troubles[key]);
  const [adding, setAdding] = useState(false);
  const { cancel, changeDepth, again, read } = useResearch.getState();
  const askCancel = () =>
    confirmDialog({ title: t("cancelTitle"), body: t("cancelBody"), cancel: t("cancelKeep"), confirm: t("cancel"), run: () => void cancel(task.task_id) });
  const depth = task.change_depth;
  const askDepth = () =>
    depth && confirmDialog({ title: t("changeTitle", { change: depth.label }), body: depth.note, cancel: t("keepDepth"), confirm: depth.label, kind: "solid", run: () => void changeDepth(task.task_id, depth.to) });
  const finished = !!task.conclusion && !isRunning(task);
  const canAdd = isRunning(task) && !!task.add_condition;
  return (
    <>
      {adding && canAdd && <ConditionForm task={task} onClose={() => setAdding(false)} />}
      <OfferedActions
        actions={[
          { key: "condition", offer: adding ? null : task.add_condition, label: t("addCondition"), icon: ListPlus, run: () => setAdding(true) },
          { key: "depth", offer: depth, label: depth?.label ?? "", icon: SearchCheck, busy: acting === "depth", run: askDepth },
          { key: "cancel", offer: task.cancel, label: t("cancel"), icon: X, busy: acting === "cancel", run: askCancel },
          { key: "again", offer: onAgain && task.again, label: t("again"), icon: RotateCw, busy: acting === "again", run: () => void again(task.task_id).then((created) => created !== null && onAgain?.(created)) },
        ]}
        after={
          onAgain && finished ? (
            <Button small icon={Share2} onClick={() => openDialog({ title: t("share.title"), body: <ShareConclusion taskId={task.task_id} />, buttons: [] })}>
              {t("share.open")}
            </Button>
          ) : null
        }
      />
      {finished && follow && (
        <div className="card-acts">
          <Button small icon={MessageCircleQuestion} onClick={follow}>
            {t("follow")}
          </Button>
        </div>
      )}
      {/* 查完以后不用再说补条件、取消那一步没做成：看它现在的样子 */}
      <StepNote trouble={isRunning(task) || trouble?.step === "again" || trouble?.trouble.kind === "unsure" ? trouble?.trouble : undefined} said={[adding ? task.add_condition?.reason : null]} onRecheck={() => void read(task.task_id)} />
    </>
  );
}
