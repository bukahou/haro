"use client";

// 一轮的显示：主人说的、haro 的回答（文字、用了的工具、卡片、出处）、没答完的说明、下面的按钮（复制、重新回答、接着写、翻以前的回答）。
// 存好了的是 TurnView（正在重新回答、接着写时也是它），正在答的是 LiveView。
import clsx from "clsx";
import { AlertTriangle, Check, ChevronDown, ChevronRight, Copy, PenLine, RefreshCw } from "lucide-react";
import { useTranslations } from "next-intl";
import { memo, useCallback, useId, useState } from "react";

import type { Change, CitedSource, ConfirmationCard, ReplyBlock, ResearchCard, Turn, TurnVersion } from "@/api/generated/model";
import { ChangeCard } from "@/components/changes/ChangeCard";
import { OfferedActions } from "@/components/OfferedActions";
import { showToast } from "@/components/overlay";
import { SourceList } from "@/components/SourceList";
import { Banner, Button, Spinner } from "@/components/ui";
import { useTimeFormat } from "@/lib/format";
import { useChat } from "@/stores/chat";
import { answerMark, draftOf, revisionOf, type LiveBlock, type LiveTurn, type RevisionRequest } from "@/stores/liveTurn";

import { AttachmentImage } from "./AttachmentImage";
import { ConfirmationCardView, ToolLine } from "./Cards";
import { answerTextOf, type CitationMark } from "./citationMarks";
import { Markdown } from "./Markdown";
import { ResearchCardView } from "./ResearchCard";
import { VersionPager } from "./VersionPager";

type Shown =
  | { type: "text"; text: string; marks?: CitationMark[]; streaming?: boolean }
  | { type: "tail"; text: string } // 系统补在回答末尾的说明（到了输出上限）
  | { type: "sources"; sources: CitedSource[] }
  | { type: "tools"; tools: { key: string; label: string; done: boolean }[] }
  | { type: "research"; research: ResearchCard }
  | { type: "confirmation"; confirmation: ConfirmationCard }
  | { type: "change"; change: Change };

// 记录里的回答 → 要显示的几块：连着的工具合成一组；以后加的、这个版本不认识的块跳过
function shownOfReply(blocks: ReplyBlock[]): Shown[] {
  const shown: Shown[] = [];
  const listed = new Set(blocks.flatMap((block) => block.sources ?? []).map((source) => source.number)); // 下面列着的才标，点了要有地方去
  blocks.forEach((block, index) => {
    const last = shown[shown.length - 1];
    if (block.type === "tool") {
      const tool = { key: String(index), label: block.label ?? block.tool ?? "", done: true };
      if (last?.type === "tools") last.tools.push(tool);
      else shown.push({ type: "tools", tools: [tool] });
    } else if (block.type === "text" && block.text) {
      const { text, marks, tail } = answerTextOf(block);
      const known = marks.map((mark) => ({ ...mark, numbers: mark.numbers.filter((number) => listed.has(number)) })).filter((mark) => mark.numbers.length);
      if (text) shown.push({ type: "text", text, marks: known });
      if (tail) shown.push({ type: "tail", text: tail.trim() });
    } else if (block.type === "sources" && block.sources?.length) {
      shown.push({ type: "sources", sources: block.sources });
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

// 接着写的：新写的接在原来最后一段文字后面（系统补的那句拿掉）；出处以新给的为准（连原来那部分的一起）
function shownContinued(reply: ReplyBlock[], blocks: LiveBlock[], answering: boolean): Shown[] {
  const more = shownOfLive(blocks, answering);
  const newSources = more.some((block) => block.type === "sources");
  const kept = shownOfReply(reply).filter((block) => block.type !== "tail" && block.type !== "sources");
  const sources = newSources ? [] : shownOfReply(reply).filter((block) => block.type === "sources");
  const [last, first] = [kept.at(-1), more[0]];
  if (last?.type === "text" && first?.type === "text") {
    return [...kept.slice(0, -1), { ...first, text: last.text + first.text, marks: last.marks }, ...more.slice(1), ...sources];
  }
  return [...kept, ...more, ...sources];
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
  const t = useTranslations("sources");
  const anchor = useId();
  const [cited, setCited] = useState<{ number: number } | null>(null); // 刚点了句子后面的哪个编号
  const onCite = useCallback((number: number) => setCited({ number }), []);
  return (
    <>
      {shown.map((block, index) => {
        switch (block.type) {
          case "tools":
            return <ToolGroup key={index} tools={block.tools} />;
          case "text":
            return (
              <div key={index} className={clsx("ai-msg", block.streaming && "streaming")}>
                <Markdown text={block.text} marks={block.marks} onCite={onCite} />
              </div>
            );
          case "tail":
            return (
              <p key={index} className="cap">
                {block.text}
              </p>
            );
          case "sources":
            return <SourceList key={index} title={t("title")} sources={block.sources} anchor={anchor} cited={cited} />;
          case "research":
            return <ResearchCardView key={index} research={block.research} conversationId={conversationId} />;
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
  );
}

function Thinking() {
  const t = useTranslations("chat");
  return (
    <div className="tool" role="status">
      <Spinner />
      {t("thinking")}
    </div>
  );
}

// 回答在换的时候（live）：重新回答的，服务端收下以后才拿掉原来的；接着写的，接在原来的后面。没换成的画回原来的
function RevisedBlocks({ turn, live, conversationId }: { turn: Turn; live: LiveTurn; conversationId: string }) {
  const draft = draftOf(live) ?? [];
  const shown = revisionOf(live.request)?.kind === "continue" ? shownContinued(turn.reply, draft, live.answering) : shownOfLive(draft, live.answering);
  return (
    <>
      <ShownBlocks shown={shown} conversationId={conversationId} busy={live.answering} />
      {live.answering && !draft.length && <Thinking />}
    </>
  );
}

interface AnswerProps {
  turn: Turn;
  conversationId: string;
  busy: boolean;
  explained: boolean; // 下面已经写着出错的说明，这里不再写没答完
  live: LiveTurn | null; // 这一轮的回答正在换（重新回答、接着写）
  revisable: boolean; // 现在能不能给「重新回答」「接着写」
}

// 一轮的回答和下面的按钮。翻到以前的回答时只能看：接着聊用的是现在这份
function Answer({ turn, conversationId, busy, explained, live, revisable }: AnswerProps) {
  const t = useTranslations("chat");
  const time = useTimeFormat();
  const [old, setOld] = useState<TurnVersion | null>(null); // 翻到了以前的哪一份；null = 现在的
  if (draftOf(live) && live) return <RevisedBlocks turn={turn} live={live} conversationId={conversationId} />;
  const { reply: blocks, ending_note: endingNote } = old ?? turn;
  const reply = blocks.filter((block) => !(block.placeholder && endingNote)); // 没有回答时系统补的那句，和 ending_note 说的是同一件事
  const replyText = reply.filter((block) => block.type === "text" && !block.placeholder).map((block) => answerTextOf(block).text).filter(Boolean).join("\n\n");
  const revise = (kind: RevisionRequest["kind"]) =>
    useChat
      .getState()
      .revise(conversationId, { kind, seq: turn.seq })
      .then((kept) => kept && showToast(t("revision.stopped")));
  return (
    <>
      {old && <p className="cap">{[t("versions.old"), old.at && time.dateTime(old.at), old.cost_label].filter(Boolean).join(" · ")}</p>}
      <ShownBlocks key={old?.version ?? "now"} shown={shownOfReply(reply)} conversationId={conversationId} busy={busy} />
      {endingNote && (old || !explained) && <p className="cap">{endingNote}</p>}
      {live?.answering ? (
        <Thinking />
      ) : (
        <OfferedActions
          quiet
          before={replyText && <CopyReply text={replyText} />}
          actions={
            revisable && !old
              ? [
                  { key: "continue", offer: turn.continue_writing, label: t("continueWriting"), icon: PenLine, run: () => void revise("continue") },
                  { key: "regenerate", offer: turn.regenerate, label: t("regenerate"), icon: RefreshCw, run: () => void revise("regenerate") },
                ]
              : []
          }
          after={(turn.versions ?? 0) > 0 && <VersionPager conversationId={conversationId} seq={turn.seq} count={turn.versions ?? 0} onShow={setOld} />}
        />
      )}
    </>
  );
}

// 流回来每一小段都会重画这一页：以前的几轮没变就不重新解析 Markdown。回答换了（answerMark 变了）就从现在的那份重新看起
export const TurnView = memo(function TurnView(props: AnswerProps) {
  const t = useTranslations("chat");
  const { turn } = props;
  return (
    <>
      {turn.attachment && <AttachmentImage attachmentId={turn.attachment} alt={t("sentImage")} />}
      {turn.said && <div className="me-msg">{turn.said}</div>}
      {turn.said && turn.terminal?.name && <p className="cap text-right">{t("saidOn", { name: turn.terminal.name })}</p>}
      <Answer key={answerMark(turn)} {...props} />
    </>
  );
});

// 这一轮没顺利答完时怎么说。说一句、点卡片、换回答的说法不一样：卡片还在上面，看它就知道做成没有；换回答的，原来的还在
function failureText(t: ReturnType<typeof useTranslations<"chat">>, live: LiveTurn, failure: NonNullable<LiveTurn["failure"]>) {
  const revision = revisionOf(live.request);
  if (revision) {
    if (failure.kind === "cut" || failure.kind === "unsure") return { title: t("unsure"), detail: t(`revision.${failure.kind === "cut" ? "cut" : live.notSent ? "unknown" : "unsure"}`) };
    const title = live.turnChanged ? "partly" : revision.kind === "regenerate" ? "notRegenerated" : "notContinued";
    return { title: t(`revision.${title}`), detail: failure.kind === "kept" ? t("revision.kept") : failure.message };
  }
  const decision = live.request.kind === "decision";
  const detail = failure.kind === "problem" ? failure.message : failure.kind === "cut" ? t("cut") : t(decision ? "decisionUnsureHint" : live.notSent ? "notFoundHint" : "unsureHint");
  if (failure.kind === "unsure") return { title: t(live.notSent ? (decision ? "decisionNotFound" : "notFound") : "unsure"), detail };
  return { title: t(live.notSent ? (decision ? "decisionNotSent" : "notSent") : "failed"), detail };
}

// 换回答的只写没换成的说明：回答画在那一轮里（TurnView）
export function LiveView({ live, conversationId, onResend, onDismiss }: { live: LiveTurn; conversationId: string; onResend: () => void; onDismiss: () => void }) {
  const t = useTranslations("chat");
  const { request } = live;
  const revising = revisionOf(request) !== null;
  const said = request.kind === "message" ? request.text : request.kind === "decision" ? t(request.confirm ? "card.confirm" : "card.cancel") : "";
  const failure = live.failure && !live.answering ? failureText(t, live, live.failure) : null;
  return (
    <>
      {live.storedSeq === null && !revising && (
        <>
          {live.imageURL && (
            <div className="me-img">
              {/* eslint-disable-next-line @next/next/no-img-element -- 本机选的图片（blob: 地址），不经 next/image */}
              <img src={live.imageURL} alt={t("sentImage")} />
            </div>
          )}
          <div className="me-msg">{said}</div>
          {live.answering && live.blocks.length === 0 && !live.failure && <Thinking />}
          <ShownBlocks shown={shownOfLive(live.blocks, live.answering)} conversationId={conversationId} busy={live.answering} />
        </>
      )}
      {live.ending && !live.answering && !revising && t.has(`ending.${live.ending}`) && <p className="cap">{t(`ending.${live.ending}`)}</p>}
      {failure && (
        <div className="max-w-[520px]">
          <Banner tone="danger" icon={AlertTriangle}>
            <div className="b">{failure.title}</div>
            <div>{failure.detail}</div>
            <div className="mt-2 flex gap-2">
              {live.notSent && !revising && (
                <Button small onClick={onResend}>
                  {t(request.kind === "decision" ? "resendDecision" : "resend")}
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
