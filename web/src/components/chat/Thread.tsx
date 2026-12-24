"use client";

// 一条对话：页头（返回、标题、更多）、几轮记录（往上翻读更早的）、正在答的那一轮、输入框。
// 数据都在 stores/chat.ts；这里只管显示和把主人的操作交过去。
import clsx from "clsx";
import { ArrowDown, MessageCircle, Mic, MoreHorizontal, VenetianMask } from "lucide-react";
import { useTranslations } from "next-intl";
import { useRouter } from "next/navigation";
import { useEffect, useLayoutEffect, useRef } from "react";

import { deleteConversation, restoreConversation } from "@/api/generated/conversations/conversations";
import type { Conversation, Outreach, Turn } from "@/api/generated/model";
import { problemMessage } from "@/api/problem";
import { openDialog, showToast } from "@/components/overlay";
import { seqOfAnchor } from "@/components/outreach/target";
import { MenuButton } from "@/components/shell/MenuButton";
import { Banner, Button, Spinner, Tag } from "@/components/ui";
import { useChanges } from "@/stores/changes";
import { hasWaitingMail, useChat } from "@/stores/chat";
import { useConversations } from "@/stores/conversations";
import { useTakesFiles } from "@/stores/files";
import { canRevise, dailyRetry, revisionOf } from "@/stores/liveTurn";
import { knownTier } from "@/stores/tiers";

import type { AboutName } from "./about";
import { Composer } from "./Composer";
import { useConversationTitle } from "./ConversationList";
import { DropToSend } from "./DropToSend";
import { TierPicker } from "./TierPicker";
import { LiveView, TurnView } from "./TurnView";

function ThreadHead({ conversation, conversationId }: { conversation: Conversation | undefined; conversationId: string }) {
  const t = useTranslations();
  const router = useRouter();
  const titleOf = useConversationTitle();
  const upsert = useConversations((state) => state.upsert);
  const remove = useConversations((state) => state.remove);
  const voice = conversation?.kind === "voice";
  const Icon = voice ? Mic : conversation?.incognito ? VenetianMask : MessageCircle;
  const askDelete = () =>
    openDialog({
      title: t("chat.deleteTitle"),
      body: t("chat.deleteBody", { title: titleOf(conversation) }),
      buttons: [
        { label: t("common.cancel"), kind: "plain" },
        {
          label: t("common.delete"),
          kind: "danger",
          run: async () => {
            await deleteConversation(conversationId);
            remove(conversationId);
            router.replace("/chat");
            showToast(t("chat.deleted"), {
              label: t("chat.undo"),
              run: async () => {
                upsert(await restoreConversation(conversationId));
                router.push(`/chat/${conversationId}`);
              },
            });
          },
        },
      ],
    });
  return (
    <div className="thread-head">
      <MenuButton />
      <span className={clsx("ico", !voice && "n")} style={{ width: 30, height: 30 }}>
        <Icon size={16} aria-hidden />
      </span>
      <div className="title ell">
        {titleOf(conversation)} {conversation?.incognito && <Tag>{t("chat.incognito")}</Tag>}
      </div>
      {conversation && (
        <TierPicker
          conversationId={conversationId}
          current={knownTier(conversation.tier)}
          onKeep={async (tier) => {
            await useConversations.getState().changeTier(conversationId, tier);
            useChat.getState().pickNextTier(conversationId, null); // 单独选的那一句不再另算
          }}
          onNext={(tier) => useChat.getState().pickNextTier(conversationId, tier)}
        />
      )}
      {conversation && !voice && (
        <button type="button" className="icon-btn mut" onClick={askDelete} aria-label={t("chat.more")} title={t("chat.deleteTitle")}>
          <MoreHorizontal size={20} />
        </button>
      )}
    </div>
  );
}

// 停在一条对话上时，隔多久看一次别处有没有新说的；有一轮正在别处答的时候看得勤一点
const catchUpEveryMillis = 15_000;
const answeringEveryMillis = 4000;
// 有今天的简报时，隔这么久连前面几轮一起重新读一次：过了零点它就打不开了，接口不再给是哪一份
const briefingEveryMillis = 60_000;
let rereadAt = 0;

const lastSeqOf = (turns: Turn[] | undefined) => turns?.at(-1)?.seq ?? 0;
const hasOutreach = (turns: Turn[], is: (outreach: Outreach) => boolean) => turns.some((turn) => turn.reply.some((block) => !!block.outreach && is(block.outreach)));

// lookForNew 补上别处新说的几轮。前面几轮里要紧的提醒也会变，这时连它们一起重新读：正等着主人应的（过一会儿说第二遍、标成没确认）；
// 还没人应、又有了新的一轮的（他在家里说话了，多半就应过了）。等着点发送的邮件也是（在手机上点了、haro 改了）。今天的简报隔得久一点看一次
async function lookForNew(conversationId: string) {
  const { catchUp, reread } = useChat.getState();
  const held = () => useChat.getState().threads[conversationId]?.turns;
  const before = held() ?? [];
  const waiting = hasOutreach(before, (outreach) => outreach.answer === "waiting") || hasWaitingMail(before);
  if (waiting || (Date.now() - rereadAt >= briefingEveryMillis && hasOutreach(before, (outreach) => !!outreach.target?.briefing_edition))) {
    rereadAt = Date.now();
    return reread(conversationId);
  }
  await catchUp(conversationId);
  if (lastSeqOf(held()) !== lastSeqOf(before) && hasOutreach(before, (outreach) => outreach.can_acknowledge)) await reread(conversationId);
}

export function Thread({ conversationId }: { conversationId: string }) {
  const t = useTranslations("chat");
  const conversation = useConversations((state) => state.list?.find((item) => item.conversation_id === conversationId));
  const state = useChat((store) => store.threads[conversationId]);
  const { load, openAt, loadOlder, reread, send, retry, stop, dismiss, takeBack, dismissReturned, askAbout, pickNextTier } = useChat.getState();
  const scroller = useRef<HTMLDivElement>(null);
  const pinned = useRef(true); // 在底部时，新内容进来跟着滚到底
  const olderAnchor = useRef<number | null>(null);
  const cameForCard = useRef(true); // 从「等你处理」「找你的」点进来的（地址里带着那张卡片、那一轮的锚点）：读到以后先翻到那里，只翻一次

  const answeringHere = !!state?.live?.answering;
  const aside = state?.aside ?? false; // 停在以前的一段
  const answeringElsewhere = !!state?.answering && !answeringHere && !aside;

  // 打开这条对话、回到这个窗口、在别处撤销了东西时：重新读最近一页，卡片上写的是现在的样子
  const touched = useChanges((changes) => changes.touched);
  useEffect(() => {
    const read = () => {
      const current = useChat.getState().threads[conversationId];
      const goal = cameForCard.current ? seqOfAnchor(window.location.hash) : null;
      if (goal !== null) void openAt(conversationId, goal);
      else if (!current?.loaded) void load(conversationId);
      else if (document.visibilityState === "visible" && !current.live?.answering) void reread(conversationId); // 这边正在回答时不读：答完会自己补
    };
    read();
    document.addEventListener("visibilitychange", read);
    return () => document.removeEventListener("visibilitychange", read);
  }, [conversationId, touched, load, openAt, reread]);

  // 停在这里时，隔一会儿补上别处（终端、手机）新说的几轮
  useEffect(() => {
    const timer = setInterval(
      () => {
        const current = useChat.getState().threads[conversationId];
        if (document.visibilityState === "visible" && !current?.live?.answering && !current?.aside) void lookForNew(conversationId);
      },
      answeringElsewhere ? answeringEveryMillis : catchUpEveryMillis,
    );
    return () => clearInterval(timer);
  }, [conversationId, answeringElsewhere]);

  const turns = state?.turns;
  const live = state?.live ?? null;
  const revision = live && revisionOf(live.request); // 正在重新回答、接着写：画在那一轮里
  const about = state?.about ?? null;
  const aboutName: AboutName = about?.label ? { state: "read", label: about.label } : { state: "unread" };
  useLayoutEffect(() => {
    const element = scroller.current;
    if (!element) return;
    if (olderAnchor.current !== null) {
      element.scrollTop = element.scrollHeight - olderAnchor.current; // 读了更早的：停在原来看的位置
      olderAnchor.current = null;
      return;
    }
    const card = cameForCard.current && window.location.hash ? document.getElementById(window.location.hash.slice(1)) : null;
    if (turns?.length && (card || seqOfAnchor(window.location.hash) === null)) cameForCard.current = false; // 那一轮不在最新的一页里：等读到再翻
    if (card) {
      card.scrollIntoView({ block: "center" });
      card.dataset.arrived = ""; // 标出是哪一条
      card.focus({ preventScroll: true });
      pinned.current = false;
    } else if (pinned.current) {
      element.scrollTop = element.scrollHeight;
    }
  }, [turns, live]);

  // 看得见的那一块变矮时（上面的说明晚一点才出来、输入框变高、手机的键盘弹出来），原来在底部的还贴着底
  const missing = !!state?.missing;
  useEffect(() => {
    const element = scroller.current;
    if (!element) return;
    const observer = new ResizeObserver(() => {
      if (pinned.current) element.scrollTop = element.scrollHeight;
    });
    observer.observe(element);
    return () => observer.disconnect();
  }, [missing]);

  const readOlder = () => {
    const element = scroller.current;
    if (element) olderAnchor.current = element.scrollHeight - element.scrollTop;
    void loadOlder(conversationId);
  };

  if (missing) {
    return (
      <section className="thread">
        <div className="no-thread">
          <MessageCircle size={32} aria-hidden />
          <p>{t("missing")}</p>
          <Button small href="/chat">
            {t("backToList")}
          </Button>
        </div>
      </section>
    );
  }

  const voice = conversation?.kind === "voice";
  return (
    <DropToSend tray={conversationId}>
      <ThreadHead conversation={conversation} conversationId={conversationId} />
      {voice && (
        <div className="mx-5 mt-3">
          <Banner tone="accent" icon={Mic}>
            {t("voiceBanner")}
          </Banner>
        </div>
      )}
      <div
        className="msgs"
        ref={scroller}
        onScroll={(event) => {
          const element = event.currentTarget;
          pinned.current = element.scrollHeight - element.scrollTop - element.clientHeight < 80;
        }}
      >
        <div className="msgs-inner">
          {state?.nextBefore != null && (
            <div className="self-center">
              <Button small kind="plain" onClick={readOlder} disabled={state.loadingOlder}>
                {state.loadingOlder ? <Spinner /> : null}
                {t("older")}
              </Button>
            </div>
          )}
          {state?.error && <Banner tone="danger">{state.error}</Banner>}
          {!state?.loaded && (
            <div className="stack" aria-busy="true">
              <div className="sk" style={{ width: "40%", alignSelf: "flex-end" }} />
              <div className="sk" style={{ width: "80%" }} />
              <div className="sk" style={{ width: "65%" }} />
            </div>
          )}
          {state?.loaded && !turns?.length && !live && !answeringElsewhere && <EmptyThread incognito={!!conversation?.incognito} />}
          {turns?.map((turn) => (
            <TurnView
              key={turn.seq}
              turn={turn}
              conversationId={conversationId}
              busy={answeringHere}
              explained={!!live?.failure && !revision && live.storedSeq === turn.seq}
              live={revision?.seq === turn.seq ? live : null}
              revisable={canRevise(live)}
              offeredBelow={dailyRetry(live) === turn.seq}
            />
          ))}
          {answeringElsewhere && (
            <div className="tool" role="status">
              <Spinner />
              {t("answeringElsewhere")}
            </div>
          )}
          {live && (
            <LiveView
              live={live}
              conversationId={conversationId}
              onResend={() => void retry(conversationId)}
              onDismiss={() => dismiss(conversationId)}
              onTakeBack={() => takeBack(conversationId)}
            />
          )}
        </div>
      </div>
      {aside && (
        <div className="aside-bar">
          <Button
            small
            icon={ArrowDown}
            onClick={() => {
              pinned.current = true;
              cameForCard.current = false;
              void load(conversationId);
            }}
          >
            {t("toLatest")}
          </Button>
          <span className="cap">{t("asideNote")}</span>
        </div>
      )}
      <Composer
        tray={conversationId}
        busy={answeringHere}
        placeholder={t("placeholder")}
        about={about}
        aboutName={aboutName}
        onDropAbout={() => askAbout(conversationId, null)}
        tier={knownTier(conversation?.tier)}
        nextTier={state?.nextTier}
        onClearNextTier={() => pickNextTier(conversationId, null)}
        returned={state?.returned}
        onDismissReturned={() => dismissReturned(conversationId)}
        resend={!voice && knownTier(conversation?.tier) !== "daily" ? "both" : "once"}
        onStop={() => void stop(conversationId)}
        onSend={(text, change) => {
          pinned.current = true;
          void send(conversationId, text, { about, tier: change ? change.tier : state?.nextTier });
          if (change?.keep) {
            void useConversations.getState().changeTier(conversationId, change.tier).catch((failure: unknown) => showToast(problemMessage(failure)));
          }
        }}
      />
    </DropToSend>
  );
}

export function EmptyThread({ incognito }: { incognito: boolean }) {
  const t = useTranslations("chat");
  const takesFiles = useTakesFiles();
  return (
    <div className="empty" style={{ margin: "auto" }}>
      <div className="big">{incognito ? <VenetianMask size={26} /> : <MessageCircle size={26} />}</div>
      <div className="b text-lg text-ink">{incognito ? t("incognitoTitle") : t("emptyTitle")}</div>
      <p className="sub mx-auto mt-1.5 max-w-xs">{incognito ? t("incognitoHint") : `${t("emptyHint")}${t(takesFiles ? "canSendFiles" : "canSendPictures")}`}</p>
    </div>
  );
}
