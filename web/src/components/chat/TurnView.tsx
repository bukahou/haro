"use client";

// 一轮的显示：主人说的、haro 的回答（文字、用了的工具、卡片、出处）、没答完的说明、下面的按钮（复制、重新回答、接着写、翻以前的回答）。
// 存好了的是 TurnView（正在重新回答、接着写时也是它），正在答的是 LiveView。
import clsx from "clsx";
import { AlertTriangle, ArrowLeftRight, Check, ChevronDown, ChevronRight, Copy, PenLine, RefreshCw, Sparkles, Square } from "lucide-react";
import { useTranslations } from "next-intl";
import { memo, useCallback, useEffect, useId, useMemo, useState } from "react";

import type { Change, CitedSource, ConfirmationCard, EventGroup, Mail, MemoryCard, Outreach, ReceiptCard, ReplyBlock, ResearchCard, SourcesKind, Turn, TurnVersion } from "@/api/generated/model";
import { problemMessage } from "@/api/problem";
import { ChangeCard } from "@/components/changes/ChangeCard";
import { EventGroupCard } from "@/components/changes/EventGroupCard";
import { ReceiptCardView } from "@/components/expenses/ReceiptCard";
import { MailCard } from "@/components/mail/MailCard";
import { OfferedActions } from "@/components/OfferedActions";
import { OutreachCard } from "@/components/outreach/OutreachCard";
import { turnAnchor } from "@/components/outreach/target";
import { confirmDialog, openDialog, showToast } from "@/components/overlay";
import { SourceList } from "@/components/SourceList";
import { Banner, Button, Group, ListRow, Spinner, Tag } from "@/components/ui";
import { useTimeFormat } from "@/lib/format";
import { useChat } from "@/stores/chat";
import { useFiles } from "@/stores/files";
import { answerMark, dailyRetry, draftOf, revisionOf, type LiveBlock, type LiveTurn, type RevisionRequest, type ThinkingSpan } from "@/stores/liveTurn";
import { usePictures } from "@/stores/pictures";
import { choiceOf, knownTier, useTiers } from "@/stores/tiers";

import { AboutSaid } from "./AboutTag";
import { ConfirmationCardView, ToolLine } from "./Cards";
import { answerTextOf, type CitationMark } from "./citationMarks";
import { SendingFiles, SentFiles } from "./Files";
import { Markdown } from "./Markdown";
import { SendingPictures, SentPictures } from "./Pictures";
import { RememberTurn } from "./RememberTurn";
import { ResearchCardView } from "./ResearchCard";
import { VersionPager } from "./VersionPager";

type Shown =
  | { type: "text"; text: string; marks?: CitationMark[]; streaming?: boolean }
  | { type: "tail"; text: string } // 系统补在回答末尾的说明（到了输出上限）
  | { type: "sources"; sources: CitedSource[]; kind?: SourcesKind; label?: string } // 引用的（标着编号）、这次看过的（没有编号）；标题由服务端给
  | { type: "tools"; tools: { key: string; label: string; done: boolean }[] }
  | { type: "research"; research: ResearchCard }
  | { type: "confirmation"; confirmation: ConfirmationCard }
  | { type: "change"; change: Change }
  | { type: "event_group"; event_group: EventGroup } // 连着记的几条日程，一张卡片
  | { type: "receipt"; receipt: ReceiptCard }
  | { type: "memory"; memory: MemoryCard } // 「haro 记得的」那一页的入口
  | { type: "mail"; mail: Mail } // 起草、改了一封邮件，等着点发送
  | { type: "outreach"; outreach: Outreach; text: string }; // haro 来找你的：说的话是后面那块文字，画在同一张卡片里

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
    } else if (block.type === "outreach" && block.outreach) {
      shown.push({ type: "outreach", outreach: block.outreach, text: "" });
    } else if (block.type === "text" && last?.type === "outreach" && !last.text) {
      last.text = block.text ?? "";
    } else if (block.type === "text" && block.text) {
      const { text, marks, tail } = answerTextOf(block);
      const known = marks.map((mark) => ({ ...mark, numbers: mark.numbers.filter((number) => listed.has(number)) })).filter((mark) => mark.numbers.length);
      if (text) shown.push({ type: "text", text, marks: known });
      if (tail) shown.push({ type: "tail", text: tail.trim() });
    } else if (block.type === "sources" && block.sources?.length) {
      shown.push({ type: "sources", sources: block.sources, kind: block.sources_kind, label: block.sources_label });
    } else if (block.type === "research" && block.research) {
      shown.push({ type: "research", research: block.research });
    } else if (block.type === "confirmation" && block.confirmation) {
      shown.push({ type: "confirmation", confirmation: block.confirmation });
    } else if (block.type === "change" && block.change) {
      shown.push({ type: "change", change: block.change });
    } else if (block.type === "event_group" && block.event_group) {
      shown.push({ type: "event_group", event_group: block.event_group });
    } else if (block.type === "receipt" && block.receipt) {
      shown.push({ type: "receipt", receipt: block.receipt });
    } else if (block.type === "memory" && block.memory) {
      shown.push({ type: "memory", memory: block.memory });
    } else if (block.type === "mail" && block.mail) {
      shown.push({ type: "mail", mail: block.mail });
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

function ShownBlocks({ shown, conversationId, busy, seq }: { shown: Shown[]; conversationId: string; busy: boolean; seq?: number }) {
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
            return <SourceList key={index} title={block.label ?? t("title")} sources={block.sources} numbered={block.kind !== "consulted"} anchor={anchor} cited={cited} />;
          case "research":
            return <ResearchCardView key={index} research={block.research} conversationId={conversationId} />;
          case "confirmation":
            return <ConfirmationCardView key={index} confirmation={block.confirmation} conversationId={conversationId} busy={busy} />;
          case "change":
            return <ChangeCard key={block.change.change_id} change={block.change} />;
          case "event_group":
            return <EventGroupCard key={block.event_group.group_id} group={block.event_group} />;
          case "receipt":
            return <ReceiptCardView key={index} card={block.receipt} />;
          case "memory":
            return (
              <Group key={index} className="memory-card">
                <ListRow href="/me/memory" icon={Sparkles} title={block.memory.title} sub={block.memory.detail} />
              </Group>
            );
          case "mail":
            return <MailCard key={index} mail={block.mail} />;
          case "outreach":
            return <OutreachCard key={block.outreach.outreach_id} outreach={block.outreach} text={block.text} seq={seq} />;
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

// 已经想了多久：服务端隔几秒报一次（span），中间自己每秒往上数
function Elapsed({ span }: { span: ThinkingSpan }) {
  const t = useTranslations("chat");
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const timer = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(timer);
  }, []);
  const seconds = span.seconds + Math.max(Math.floor((now - span.at) / 1000), 0);
  return (
    <span className="num" role="timer">
      {seconds < 60 ? t("elapsedSeconds", { seconds }) : t("elapsedMinutes", { minutes: Math.floor(seconds / 60), seconds: seconds % 60 })}
    </span>
  );
}

// 还没写出字的时候：在想（服务端说在想的，写已经想了多久），旁边能停。读屏只报「正在想」一次，不跟着每秒念
function Thinking({ live, conversationId, label }: { live: LiveTurn; conversationId: string; label?: string }) {
  const t = useTranslations("chat");
  const { thinking } = live;
  return (
    <div className="tool thinking">
      <Spinner />
      <span role="status">{label ?? (thinking?.label || t("thinking"))}</span>
      {thinking && <Elapsed key={thinking.at} span={thinking} />}
      <button type="button" className="act" onClick={() => void useChat.getState().stop(conversationId)}>
        <Square size={12} fill="currentColor" aria-hidden />
        {t("stop")}
      </button>
    </div>
  );
}

// 回答在换的时候（live）：重新回答的，服务端收下以后才拿掉原来的；接着写的，接在原来的后面。没换成的画回原来的
function RevisedBlocks({ turn, live, conversationId }: { turn: Turn; live: LiveTurn; conversationId: string }) {
  const draft = draftOf(live) ?? [];
  const writing = live.answering && !live.thinking;
  const shown = revisionOf(live.request)?.kind === "continue" ? shownContinued(turn.reply, draft, writing) : shownOfLive(draft, writing);
  return (
    <>
      <ShownBlocks shown={shown} conversationId={conversationId} busy={live.answering} />
      {live.answering && (live.thinking || !draft.length) && <Thinking live={live} conversationId={conversationId} />}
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
  offeredBelow?: boolean; // 下面出错的说明里已经有「用日常重新回答」，这里不再给一个
}

// 换到花费高的那一档之前先问一句：现在用不用得了、大约多少钱，点的时候才去取
function useOtherTier(conversationId: string, turn: Turn, regenerate: (tier: string) => void) {
  const t = useTranslations();
  const other = knownTier(turn.tier) === "daily" ? "hard" : "daily";
  const label = useTiers((state) => choiceOf(state.choices, other)?.label); // 没有另一档的（不是管理员……）不给
  const [asking, setAsking] = useState(false);
  const ask = async () => {
    setAsking(true);
    try {
      const choice = choiceOf((await useTiers.getState().readFor(conversationId)).choices, other);
      if (!choice?.available) {
        openDialog({ title: t("chat.tier.unavailable", { tier: label ?? "" }), body: choice?.reason, buttons: [{ label: t("chat.dismiss"), kind: "plain" }] });
      } else if (choice.switch_note) {
        const title = t("chat.tier.regenerate", { tier: choice.label });
        confirmDialog({ title, body: choice.switch_note, cancel: t("common.cancel"), confirm: t("chat.regenerate"), kind: "solid", run: () => regenerate(other) });
      } else {
        regenerate(other);
      }
    } catch (failure) {
      showToast(problemMessage(failure));
    } finally {
      setAsking(false);
    }
  };
  return { label, asking, ask };
}

// 一轮的回答和下面的按钮。翻到以前的回答时只能看：接着聊用的是现在这份
function Answer({ turn, conversationId, busy, explained, live, revisable, offeredBelow }: AnswerProps) {
  const t = useTranslations("chat");
  const time = useTimeFormat();
  const [old, setOld] = useState<TurnVersion | null>(null); // 翻到了以前的哪一份；null = 现在的
  const revise = (kind: RevisionRequest["kind"], tier?: string) =>
    useChat
      .getState()
      .revise(conversationId, { kind, seq: turn.seq, ...(tier && { tier }) })
      .then((kept) => kept && showToast(t("revision.stopped")));
  const other = useOtherTier(conversationId, turn, (tier) => void revise("regenerate", tier));
  if (draftOf(live) && live) return <RevisedBlocks turn={turn} live={live} conversationId={conversationId} />;
  const { reply: blocks, ending_note: endingNote } = old ?? turn;
  const reply = blocks.filter((block) => !(block.placeholder && endingNote)); // 没有回答时系统补的那句，和 ending_note 说的是同一件事
  const reached = reply.some((block) => block.type === "outreach"); // haro 来找你的：是一张卡片，下面不给「复制」
  const replyText = reached ? "" : reply.filter((block) => block.type === "text" && !block.placeholder).map((block) => answerTextOf(block).text).filter(Boolean).join("\n\n");
  const tierLabel = (old ?? turn).tier_label;
  return (
    <>
      {old && <p className="cap">{[t("versions.old"), old.at && time.dateTime(old.at), old.cost_label].filter(Boolean).join(" · ")}</p>}
      <ShownBlocks key={old?.version ?? "now"} shown={shownOfReply(reply)} conversationId={conversationId} busy={busy} seq={turn.seq} />
      {endingNote && (old || !explained) && <p className="cap">{endingNote}</p>}
      {live?.answering ? (
        <Thinking live={live} conversationId={conversationId} />
      ) : (
        <OfferedActions
          quiet
          before={
            (replyText || tierLabel) && (
              <>
                {tierLabel && <Tag>{tierLabel}</Tag>}
                {replyText && <CopyReply text={replyText} />}
              </>
            )
          }
          actions={
            revisable && !old
              ? [
                  { key: "continue", offer: turn.continue_writing, label: t("continueWriting"), icon: PenLine, run: () => void revise("continue") },
                  { key: "regenerate", offer: turn.regenerate, label: t("regenerate"), icon: RefreshCw, run: () => void revise("regenerate") },
                  { key: "other", offer: other.label && !offeredBelow ? turn.regenerate : null, label: t("tier.regenerate", { tier: other.label ?? "" }), icon: ArrowLeftRight, busy: other.asking, run: () => void other.ask() },
                ]
              : []
          }
          after={
            <>
              {(turn.versions ?? 0) > 0 && <VersionPager conversationId={conversationId} seq={turn.seq} count={turn.versions ?? 0} onShow={setOld} />}
              {turn.said && !old && <RememberTurn turn={turn} conversationId={conversationId} />}
            </>
          }
        />
      )}
    </>
  );
}

// 流回来每一小段都会重画这一页：以前的几轮没变就不重新解析 Markdown。回答换了（answerMark 变了）就从现在的那份重新看起
export const TurnView = memo(function TurnView(props: AnswerProps) {
  const t = useTranslations("chat");
  const { turn } = props;
  const { attachments, attachment } = turn;
  const attached = useMemo(() => attachments ?? (attachment ? [attachment] : []), [attachments, attachment]); // 以前的服务端只给第一张
  return (
    <>
      <SentPictures ids={attached} />
      <SentFiles files={turn.files} />
      <AboutSaid about={turn.about} gone />
      {turn.said && (
        <div className="me-msg" id={turnAnchor(turn.seq)} tabIndex={-1}>
          {turn.said}
        </div>
      )}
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
export function LiveView({ live, conversationId, onResend, onDismiss, onTakeBack }: { live: LiveTurn; conversationId: string; onResend: () => void; onDismiss: () => void; onTakeBack: () => void }) {
  const daily = useTiers((state) => choiceOf(state.choices, "daily")?.label);
  const t = useTranslations("chat");
  const { request } = live;
  const revising = revisionOf(request) !== null;
  const said = request.kind === "message" ? request.text : request.kind === "decision" ? t(request.confirm ? "card.confirm" : "card.cancel") : "";
  const sendingPictures = usePictures((state) => request.kind === "message" && request.pictures.some((key) => state.known[key]?.done === false)); // 图还没传完，话还没说出去
  const sendingFiles = useFiles((state) => request.kind === "message" && request.files.some((key) => state.known[key]?.done === false));
  const retrySeq = dailyRetry(live);
  const ownWords = request.kind === "message" && live.storedSeq === null && live.failure?.kind === "unsure"; // 不知道收到没有的那一句
  const failure = live.failure && !live.answering ? failureText(t, live, live.failure) : null;
  return (
    <>
      {live.storedSeq === null && !revising && (
        <>
          {request.kind === "message" && (
            <>
              <SendingPictures keys={request.pictures} />
              <SendingFiles keys={request.files} />
              <AboutSaid about={request.about} gone={false} />
            </>
          )}
          {said && <div className="me-msg">{said}</div>}
          <ShownBlocks shown={shownOfLive(live.blocks, live.answering && !live.thinking)} conversationId={conversationId} busy={live.answering} />
          {live.answering && (live.thinking || (live.blocks.length === 0 && !live.failure)) && <Thinking live={live} conversationId={conversationId} label={sendingPictures ? t("sendingPictures") : sendingFiles ? t("sendingFiles") : undefined} />}
        </>
      )}
      {live.ending && !live.answering && !revising && t.has(`ending.${live.ending}`) && <p className="cap">{t(`ending.${live.ending}`)}</p>}
      {failure && (
        <div className="max-w-[520px]">
          <Banner tone="danger" icon={AlertTriangle}>
            <div className="b">{failure.title}</div>
            <div>{failure.detail}</div>
            <div className="mt-2 flex flex-wrap gap-2">
              {retrySeq !== null && (
                <Button small onClick={() => void useChat.getState().revise(conversationId, { kind: "regenerate", seq: retrySeq, tier: "daily" })}>
                  {t("tier.regenerate", { tier: daily ?? t("tier.usual") })}
                </Button>
              )}
              {live.notSent && !revising && (
                <Button small onClick={onResend}>
                  {t(request.kind === "decision" ? "resendDecision" : "resend")}
                </Button>
              )}
              {/* 没说成的话不能一点就没了：给的是放回输入框，不是「知道了」 */}
              <Button small kind="plain" onClick={ownWords ? onTakeBack : onDismiss}>
                {t(ownWords ? "takeBack" : "dismiss")}
              </Button>
            </div>
          </Banner>
        </div>
      )}
    </>
  );
}
