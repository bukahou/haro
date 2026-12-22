"use client";

// 聊天里的卡片：派出去的后台调查（进度和结论从调查的接口读）、要主人确认的操作（点确认 / 取消 / 再来一次，交给后端）。
// 改动的卡片在 components/changes/（「最近的改动」那一页也用）。
import { AlertTriangle, Check, FlaskConical, History, X, type LucideIcon } from "lucide-react";
import { useTranslations } from "next-intl";
import { useEffect, useState } from "react";

import { getResearchTask } from "@/api/generated/memory/memory";
import type { ConfirmationCard as Confirmation, ResearchCard as Research, ResearchTask } from "@/api/generated/model";
import { FieldChanges, LongText, StepNote } from "@/components/changes/parts";
import { cardAnchor } from "@/components/chat/cardAnchor";
import { Markdown } from "@/components/chat/Markdown";
import { researchTone } from "@/components/me/researchTone";
import { Button, Ico, Spinner, Tag, type IcoTone } from "@/components/ui";
import { timeOf } from "@/lib/calendarDays";
import { cardKey, useChat } from "@/stores/chat";

// 调查还在查时，多久再读一次进度
const researchPollMillis = 15_000;

export function ResearchCardView({ research }: { research: Research }) {
  const t = useTranslations("chat.research");
  const [task, setTask] = useState<ResearchTask | null>(null);
  useEffect(() => {
    let alive = true;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const read = () =>
      getResearchTask(research.task_id).then(
        (latest) => {
          if (!alive) return;
          setTask(latest);
          if (latest.status === "queued" || latest.status === "running") timer = setTimeout(read, researchPollMillis);
        },
        () => {
          if (alive) timer = setTimeout(read, researchPollMillis); // 一次没读到：卡片先显示问题，过一会儿再读
        },
      );
    void read();
    return () => {
      alive = false;
      clearTimeout(timer);
    };
  }, [research.task_id]);
  const running = !task || task.status === "queued" || task.status === "running";
  return (
    <div className="res-card">
      <div className="between">
        <span className="hstack sub">
          <FlaskConical size={16} aria-hidden />
          {t("title")}
        </span>
        {task ? (
          <Tag tone={researchTone[task.status]}>
            {running && <Spinner />}
            {task.status_label}
          </Tag>
        ) : (
          <Spinner />
        )}
      </div>
      <div className="b">{research.question}</div>
      {task?.conclusion && (
        <div className="ai-msg excerpt two">
          <Markdown text={task.conclusion} />
        </div>
      )}
      {task?.stop_reason && !task.conclusion && <div className="cap">{task.stop_reason}</div>}
      {running && <div className="cap">{t("running")}</div>}
      <div>
        <Button small href={`/me/research/${research.task_id}`}>
          {task?.conclusion ? t("open") : t("details")}
        </Button>
      </div>
    </div>
  );
}

// 确认卡片每种状态的图标；状态以后会加新的值，没见过的用一般的样子
const confirmationLooks: Record<string, { icon: LucideIcon; tone: IcoTone }> = {
  open: { icon: AlertTriangle, tone: "danger" },
  confirmed: { icon: Check, tone: "accent" },
  cancelled: { icon: X, tone: "neutral" },
  failed: { icon: AlertTriangle, tone: "danger" },
};

// 到点以后隔多久再读：这台设备的钟和服务端的差一点，早读了还是没过期
const expirySlackMillis = 1000;

// ConfirmationCardView 是一次要确认的操作：要动哪几条、改成什么、现在怎样都是服务端给的，能不能点只看 open。
export function ConfirmationCardView({ confirmation, conversationId, busy }: { confirmation: Confirmation; conversationId: string; busy: boolean }) {
  const t = useTranslations("chat.confirmation");
  const { action_id: id, expires_at: expiresAt } = confirmation;
  const key = cardKey(conversationId, id);
  const decided = useChat((state) => state.decided[key] ?? false); // 刚在这里点过、服务端收下了
  const reopening = useChat((state) => state.reopening[key] ?? false);
  const trouble = useChat((state) => state.cardTroubles[key]);
  const { decide, reopen, rereadCard, recheckCard } = useChat.getState();
  const open = confirmation.open && !decided;
  useEffect(() => {
    if (!open) return;
    const timer = setTimeout(() => void rereadCard(conversationId, id), Math.max(Date.parse(expiresAt) - Date.now(), 0) + expirySlackMillis);
    return () => clearTimeout(timer);
  }, [open, expiresAt, conversationId, id, rereadCard]);
  const look = confirmationLooks[confirmation.state] ?? { icon: History, tone: "neutral" };
  const items = confirmation.items ?? [];
  const changed = (item: (typeof items)[number]) => item.before != null || item.after != null; // 改的是哪一项；都没有的是要动的一条
  return (
    <div className="confirm-card" id={cardAnchor(id)}>
      <div className="hstack" style={{ alignItems: "flex-start", gap: 12 }}>
        <Ico icon={look.icon} tone={look.tone} />
        <div className="grow">
          <div className="wrap items-center">
            <span className="b">{confirmation.label}</span>
            {confirmation.source === "terminal" && <Tag>{t("fromHome")}</Tag>}
          </div>
          <div className="sub">{decided && confirmation.open ? t("working") : (confirmation.state_label ?? t(open ? "needed" : "closed"))}</div>
        </div>
      </div>
      {items.length > 0 && (
        <div className="confirm-items">
          {items.map((item, index) =>
            changed(item) ? (
              <FieldChanges key={index} fields={[item]} />
            ) : (
              <div key={index}>
                <LongText text={item.label} />
                {item.detail && <div className="sub">{item.detail}</div>}
              </div>
            ),
          )}
        </div>
      )}
      {confirmation.items_note && <div className="cap">{confirmation.items_note}</div>}
      {confirmation.reason && <div className="sub">{confirmation.reason}</div>}
      {open && (
        <>
          <div className="card-acts">
            <Button small disabled={busy} onClick={() => void decide(conversationId, id, false)}>
              {t("cancel")}
            </Button>
            <Button small kind="danger" disabled={busy} onClick={() => void decide(conversationId, id, true)}>
              {t("confirm")}
            </Button>
          </div>
          <div className="cap num">{t("until", { time: timeOf(expiresAt) })}</div>
        </>
      )}
      {confirmation.can_retry && (
        <div className="card-acts">
          <Button small disabled={reopening} onClick={() => void reopen(conversationId, id)}>
            {reopening && <Spinner />}
            {t("retry")}
          </Button>
          <span className="cap">{t("retryHint")}</span>
        </div>
      )}
      {/* 已经重新等确认了，或者别处处理了：不用再说「再来一次」做成没有 */}
      <StepNote trouble={confirmation.can_retry || trouble?.kind === "problem" ? trouble : undefined} said={[confirmation.reason]} onRecheck={() => void recheckCard(conversationId, id)} />
    </div>
  );
}

// ToolLine 是一个工具：在做时转圈，做完打勾；文字是后端给的说明
export function ToolLine({ label, done }: { label: string; done: boolean }) {
  return (
    <div className="tool">
      {done ? <Check size={16} className="acc" aria-hidden /> : <Spinner />}
      {label}
    </div>
  );
}
