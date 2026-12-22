"use client";

// 一轮的显示：主人说的、haro 的回答（文字、用了的工具、卡片）、没答完的说明。存好了的是 TurnView，正在答的是 LiveView。
import clsx from "clsx";
import { AlertTriangle, Check, ChevronDown, ChevronRight, Copy } from "lucide-react";
import { useTranslations } from "next-intl";
import { memo, useState } from "react";

import type { Change, ConfirmationCard, ReplyBlock, ResearchCard, Turn } from "@/api/generated/model";
import { ChangeCard } from "@/components/changes/ChangeCard";
import { showToast } from "@/components/overlay";
import { Banner, Button, Spinner } from "@/components/ui";
import type { LiveBlock, LiveTurn } from "@/stores/liveTurn";

import { AttachmentImage } from "./AttachmentImage";
import { ConfirmationCardView, ResearchCardView, ToolLine } from "./Cards";
import { Markdown } from "./Markdown";

type Shown =
  | { type: "text"; text: string; streaming?: boolean }
  | { type: "tools"; tools: { key: string; label: string; done: boolean }[] }
  | { type: "research"; research: ResearchCard }
  | { type: "confirmation"; confirmation: ConfirmationCard }
  | { type: "change"; change: Change };

// 记录里的回答 → 要显示的几块：连着的工具合成一组；以后加的、这个版本不认识的块跳过
function shownOfReply(blocks: ReplyBlock[]): Shown[] {
  const shown: Shown[] = [];
  blocks.forEach((block, index) => {
    const last = shown[shown.length - 1];
    if (block.type === "tool") {
      const tool = { key: String(index), label: block.label ?? block.tool ?? "", done: true };
      if (last?.type === "tools") last.tools.push(tool);
      else shown.push({ type: "tools", tools: [tool] });
    } else if (block.type === "text" && block.text) {
      shown.push({ type: "text", text: block.text });
    } else if (block.type === "research" && block.research) {
      shown.push({ type: "research", research: block.research });
    } else if (block.type === "confirmation" && block.confirmation) {
      shown.push({ type: "confirmation", confirmation: block.confirmation });
    } else if (block.type === "change" && block.change) {
      shown.push({ type: "change", change: block.change });
    }
  });
  return shown;
}

// 正在答的这一轮 → 要显示的几块（最后一段文字带着光标）
function shownOfLive(blocks: LiveBlock[], answering: boolean): Shown[] {
  const shown: Shown[] = [];
  blocks.forEach((block, index) => {
    const last = shown[shown.length - 1];
    if (block.type === "tool") {
      const tool = { key: block.callId || String(index), label: block.label, done: block.done };
      if (last?.type === "tools") last.tools.push(tool);
      else shown.push({ type: "tools", tools: [tool] });
    } else if (block.type === "text") {
      shown.push({ type: "text", text: block.text, streaming: answering && index === blocks.length - 1 });
    } else {
      shown.push(block);
    }
  });
  return shown;
}

// 一组工具：只有一个、或者还在做时一行一行列出来；都做完、不止一个时收成「用了 N 个工具」，点开看每一个
function ToolGroup({ tools }: { tools: { key: string; label: string; done: boolean }[] }) {
  const t = useTranslations("chat");
  const [open, setOpen] = useState(false);
  const folded = tools.length > 1 && tools.every((tool) => tool.done);
  if (!folded) {
    return (
      <div className="stack" style={{ gap: 6 }}>
        {tools.map((tool) => (
          <ToolLine key={tool.key} label={tool.label} done={tool.done} />
        ))}
      </div>
    );
  }
  return (
    <div>
      <button type="button" className="tool tool-fold" onClick={() => setOpen(!open)} aria-expanded={open}>
        <Check size={16} className="acc" aria-hidden />
        {t("usedTools", { count: tools.length })}
        {open ? <ChevronDown size={14} aria-hidden /> : <ChevronRight size={14} aria-hidden />}
      </button>
      {open && (
        <div className="stack ml-6 mt-1.5" style={{ gap: 4 }}>
          {tools.map((tool) => (
            <div key={tool.key} className="tool">
              {tool.label}
            </div>
          ))}
        </div>
      )}
    </div>
  );
}

function ShownBlocks({ shown, conversationId, busy }: { shown: Shown[]; conversationId: string; busy: boolean }) {
  return (
    <>
      {shown.map((block, index) => {
        switch (block.type) {
          case "tools":
            return <ToolGroup key={index} tools={block.tools} />;
          case "text":
            return (
              <div key={index} className={clsx("ai-msg", block.streaming && "streaming")}>
                <Markdown text={block.text} />
              </div>
            );
          case "research":
            return <ResearchCardView key={index} research={block.research} />;
          case "confirmation":
            return <ConfirmationCardView key={index} confirmation={block.confirmation} conversationId={conversationId} busy={busy} />;
          case "change":
            return <ChangeCard key={block.change.change_id} change={block.change} />;
        }
      })}
    </>
  );
}

function CopyReply({ text }: { text: string }) {
  const t = useTranslations("chat");
  return (
    <div className="msg-acts">
      <button
        type="button"
        className="icon-btn mut"
        aria-label={t("copy")}
        title={t("copy")}
        onClick={() =>
          navigator.clipboard.writeText(text).then(
            () => showToast(t("copied")),
            () => showToast(t("copyFailed")),
          )
        }
      >
        <Copy size={18} />
      </button>
    </div>
  );
}

// 流回来每一小段都会重画这一页：以前的几轮没变就不重新解析 Markdown。explained：下面已经写着出错的说明，这里不再写没答完
export const TurnView = memo(function TurnView({ turn, conversationId, busy, explained }: { turn: Turn; conversationId: string; busy: boolean; explained: boolean }) {
  const t = useTranslations("chat");
  const reply = turn.reply.filter((block) => !(block.placeholder && turn.ending_note)); // 没有回答时系统补的那句，和 ending_note 说的是同一件事
  const replyText = reply.filter((block) => block.type === "text" && block.text && !block.placeholder).map((block) => block.text).join("\n\n");
  return (
    <>
      {turn.attachment && <AttachmentImage attachmentId={turn.attachment} alt={t("sentImage")} />}
      {turn.said && <div className="me-msg">{turn.said}</div>}
      {turn.said && turn.terminal?.name && <p className="cap text-right">{t("saidOn", { name: turn.terminal.name })}</p>}
      <ShownBlocks shown={shownOfReply(reply)} conversationId={conversationId} busy={busy} />
      {turn.ending_note && !explained && <p className="cap">{turn.ending_note}</p>}
      {replyText && <CopyReply text={replyText} />}
    </>
  );
});

// 这一轮没顺利答完时怎么说。说一句和点卡片的说法不一样：卡片还在上面，看它就知道做成没有
function failureText(t: ReturnType<typeof useTranslations<"chat">>, live: LiveTurn, failure: NonNullable<LiveTurn["failure"]>) {
  const decision = live.request.kind === "decision";
  const detail = failure.kind === "problem" ? failure.message : failure.kind === "cut" ? t("cut") : t(decision ? "decisionUnsureHint" : live.notSent ? "notFoundHint" : "unsureHint");
  if (failure.kind === "unsure") return { title: t(live.notSent ? (decision ? "decisionNotFound" : "notFound") : "unsure"), detail };
  return { title: t(live.notSent ? (decision ? "decisionNotSent" : "notSent") : "failed"), detail };
}

export function LiveView({ live, conversationId, onResend, onDismiss }: { live: LiveTurn; conversationId: string; onResend: () => void; onDismiss: () => void }) {
  const t = useTranslations("chat");
  const said = live.request.kind === "message" ? live.request.text : t(live.request.confirm ? "card.confirm" : "card.cancel");
  const failure = live.failure && !live.answering ? failureText(t, live, live.failure) : null;
  return (
    <>
      {live.storedSeq === null && (
        <>
          {live.imageURL && (
            <div className="me-img">
              {/* eslint-disable-next-line @next/next/no-img-element -- 本机选的图片（blob: 地址），不经 next/image */}
              <img src={live.imageURL} alt={t("sentImage")} />
            </div>
          )}
          <div className="me-msg">{said}</div>
          {live.answering && live.blocks.length === 0 && !live.failure && (
            <div className="tool">
              <Spinner />
              {t("thinking")}
            </div>
          )}
          <ShownBlocks shown={shownOfLive(live.blocks, live.answering)} conversationId={conversationId} busy={live.answering} />
        </>
      )}
      {live.ending && !live.answering && t.has(`ending.${live.ending}`) && <p className="cap">{t(`ending.${live.ending}`)}</p>}
      {failure && (
        <div className="max-w-[520px]">
          <Banner tone="danger" icon={AlertTriangle}>
            <div className="b">{failure.title}</div>
            <div>{failure.detail}</div>
            <div className="mt-2 flex gap-2">
              {live.notSent && (
                <Button small onClick={onResend}>
                  {t(live.request.kind === "decision" ? "resendDecision" : "resend")}
                </Button>
              )}
              <Button small kind="plain" onClick={onDismiss}>
                {t("dismiss")}
              </Button>
            </div>
          </Banner>
        </div>
      )}
    </>
  );
}
