"use client";

// 各条对话已经读到的几轮，和正在答的那一轮（live）。放在 store 里而不是组件里：新对话发出第一句后地址从 /chat/new 换成
// /chat/<编号>、切到别的页再回来，都不打断正在流回来的回答。
import { create } from "zustand";

import messages from "../../messages/zh.json";

import { knownBlocks as blocks } from "@/api/blocks";
import { createConversation, listTurns, retryConfirmation, stopTurn, updateConversation } from "@/api/generated/conversations/conversations";
import type { AnswerTier, Change, ChatEvent, Conversation, ReplyBlock, Turn, TurnAbout, TurnPage } from "@/api/generated/model";
import { fieldProblemsOf, problemMessage, problemOf } from "@/api/problem";
import { decideStream, reviseStream, sendMessageStream, StreamCutError } from "@/api/stream";
import { without } from "@/lib/without";

import { useAccount } from "./account";
import { nextRead, useChanges, type StepTrouble } from "./changes";
import { useConversations } from "./conversations";
import { filesOf, useFiles } from "./files";
import { answerMark, applyEvent, revisionOf, supersede, type LiveBlock, type LiveRequest, type LiveTurn, type RevisionRequest } from "./liveTurn";
import { useMails } from "./mails";
import { useOutreach } from "./outreach";
import { picturesOf, usePictures } from "./pictures";
import { useReceipts } from "./receipts";
import { knownTier } from "./tiers";
import { whenUploaded } from "./uploadTrays";

// 没发出去、交回输入框的那一句：有图没传成、服务端说不行（到上限了、哪一张图不要、上一句还在答……）、没有网络。字、图片、文件原样放回去
//（图片、文件在 usePictures、useFiles 的那一排里），改不改、要不要换一档由主人定
export interface ReturnedMessage {
  text: string;
  message: string | null; // 为什么没发出去；null = 主人自己停下的
  code: string | null; // 服务端的错误码
}

export interface SendOptions {
  about?: TurnAbout | null; // 带着哪一条问（一条日程、一笔账、一个调查、一件要办的）
  tier?: AnswerTier | null; // 只有这一句用哪一档
}

export interface ThreadState {
  turns: Turn[]; // 旧的在前
  nextBefore: number | null; // 再往前翻时带的 before；null = 到头了
  aside: boolean; // 停在以前的一段（从「找你的」点进来的那一轮附近）：后面还有没读的，不接着读新的
  loaded: boolean;
  missing: boolean; // 这条对话不在了（删了 / 不是自己的）
  error: string | null;
  loadingOlder: boolean;
  answering: boolean; // 服务端说这条对话现在有一轮正在答（家里说的、别的设备上打的、刷新页面之前说的都算）
  live: LiveTurn | null;
  about: TurnAbout | null; // 下一句带着哪一条问
  nextTier: AnswerTier | null; // 只有下一句用哪一档；null = 照这条对话的
  returned: ReturnedMessage | null;
}

const emptyThread: ThreadState = { turns: [], nextBefore: null, aside: false, loaded: false, missing: false, error: null, loadingOlder: false, answering: false, live: null, about: null, nextTier: null, returned: null };

// 连接断了以后，隔多久看一次这一轮存好了没有、最多看多久（服务端照样会答完）
const recoverEveryMillis = 5000;
const recoverForMillis = 10 * 60_000;
// 不知道收到没有的，查到几次都没有才说没发出去（刚收到的可能还在答，答完才有记录；这时重发服务端会说上一句还在答，也不会答两遍）
const absentChecks = 2;

// 起标题是后台做的，第一轮答完后过一会儿才有：答完时读一次列表，过一会儿再读一次
const titleRecheckMillis = 8000;

// 翻到以前的一轮时，后面再带几轮：看得出前后在说什么
const turnsAfterGoal = 5;

// 新读到的几轮并进手上的（旧的在前，同一轮以新读到的为准）；比手上最早的还早的不要，那些由往前翻接上。没有不一样的就原样交回，
// 画面不重画、不滚动。
export function mergeTurns(held: Turn[], read: Turn[]): Turn[] {
  const bySeq = new Map(held.map((turn) => [turn.seq, turn]));
  const earliest = held[0]?.seq ?? 0;
  let changed = false;
  for (const turn of read) {
    if (turn.seq < earliest || JSON.stringify(bySeq.get(turn.seq)) === JSON.stringify(turn)) continue;
    bySeq.set(turn.seq, turn);
    changed = true;
  }
  return changed ? [...bySeq.values()].sort((a, b) => a.seq - b.seq) : held;
}

// 几轮里全部的改动卡片，合成一张的几条日程也算
const changesIn = (turns: Turn[]) => turns.flatMap((turn) => turn.reply.flatMap((block) => (block.type === "change" && block.change ? [block.change] : block.type === "event_group" ? (block.event_group?.items ?? []) : [])));

const receiptsIn = (turns: Turn[]) => turns.flatMap((turn) => turn.reply.flatMap((block) => (block.type === "receipt" && block.receipt ? [block.receipt] : [])));

const outreachIn = (turns: Turn[]) => turns.flatMap((turn) => turn.reply.flatMap((block) => (block.type === "outreach" && block.outreach ? [block.outreach] : [])));

const mailsIn = (turns: Turn[]) => turns.flatMap((turn) => turn.reply.flatMap((block) => (block.type === "mail" && block.mail ? [block.mail] : [])));

// 这几轮里还等着点发送的邮件：haro 可能刚改了、按他说的不要了，别处也可能点了，要连前面几轮一起重新读
const waitingMails = (turns: Turn[]) => mailsIn(turns).filter((mail) => mail.can_send && (useMails.getState().known[mail.mail_id]?.mail.can_send ?? true));
export const hasWaitingMail = (turns: Turn[]) => waitingMails(turns).length > 0;

// 读到的几轮里，改动、小票、haro 找你的消息、起草的邮件现在的样子别的页也看：记进各自的 store
function learnFrom(turns: Turn[], read: number) {
  useChanges.getState().learn(changesIn(turns), read);
  useOutreach.getState().learn(outreachIn(turns), read);
  useMails.getState().learn(mailsIn(turns), read);
  const cards = receiptsIn(turns);
  useReceipts.getState().learn(cards.flatMap((card) => card.receipt ?? []), read);
  for (const card of cards) if (!card.receipt) useReceipts.getState().forget(card.receipt_id, card.note);
}

// 要确认的操作在一条对话里才不重复（act_1、act_2……）：几条对话记在一起的表用这个当键
export const cardKey = (conversationId: string, actionId: string) => `${conversationId}/${actionId}`;

const cardIn = (block: ReplyBlock | LiveBlock, actionId: string) => block.type === "confirmation" && block.confirmation?.action_id === actionId;

// 读回来的记录里有没有这一轮：说了话的按原话和带的图认，点卡片的按新的一轮认（同一条对话里别处也可能在说）
function storedTurn(turns: Turn[], live: LiveTurn): Turn | undefined {
  const { request } = live;
  if (request.kind === "decision") return turns.find((turn) => turn.seq > live.sinceSeq);
  if (request.kind !== "message") return undefined;
  const attached = picturesOf(request.pictures).map((picture) => picture.attachmentId);
  const files = filesOf(request.files).map((file) => file.uploaded?.file_id);
  const same = (turn: Turn) =>
    turn.said === request.text &&
    (turn.attachments === undefined || turn.attachments.join() === attached.join()) &&
    (turn.files === undefined || turn.files.map((file) => file.file_id).join() === files.join());
  return turns.find((turn) => turn.seq > live.sinceSeq && same(turn));
}

// letGo 放掉这一句带的图片、文件（kept：接着还要用的那一句）：服务端存着了，或者不发了
function letGo(live: LiveTurn | null, kept?: LiveRequest) {
  if (live?.request.kind !== "message") return;
  const held = kept?.kind === "message" ? [...kept.pictures, ...kept.files] : [];
  usePictures.getState().release(live.request.pictures.filter((key) => !held.includes(key)));
  useFiles.getState().release(live.request.files.filter((key) => !held.includes(key)));
}

interface ChatState {
  threads: Record<string, ThreadState>;
  // 下面三张表的键是 cardKey
  decided: Record<string, true>; // 点过确认 / 取消、服务端收下了的操作：卡片不再能点
  reopening: Record<string, true>; // 点了「再来一次」、还没有回答的操作
  cardTroubles: Record<string, StepTrouble>; // 「再来一次」没顺利做完的说明
  load: (conversationId: string) => Promise<void>;
  openAt: (conversationId: string, seq: number) => Promise<void>;
  loadOlder: (conversationId: string) => Promise<void>;
  catchUp: (conversationId: string, fromSeq?: number) => Promise<void>;
  reread: (conversationId: string, seq?: number) => Promise<void>;
  rereadCard: (conversationId: string, actionId: string) => Promise<void>;
  reopen: (conversationId: string, actionId: string) => Promise<void>;
  recheckCard: (conversationId: string, actionId: string) => Promise<void>;
  start: (incognito: boolean, tier?: AnswerTier, draft?: Conversation) => Promise<Conversation>; // draft：为了传文件先建好的那一条
  askAbout: (conversationId: string, about: TurnAbout | null) => void;
  pickNextTier: (conversationId: string, tier: AnswerTier | null) => void;
  send: (conversationId: string, text: string, options?: SendOptions) => Promise<void>; // 带上输入框里选好的图片、文件
  revise: (conversationId: string, request: RevisionRequest) => Promise<boolean>;
  decide: (conversationId: string, actionId: string, confirm: boolean) => Promise<void>;
  retry: (conversationId: string) => Promise<void>;
  stop: (conversationId: string) => Promise<void>;
  dismiss: (conversationId: string) => void;
  takeBack: (conversationId: string) => void; // 不知道收到没有的那一句，放回输入框自己改
  dismissReturned: (conversationId: string) => void;
}

export const useChat = create<ChatState>((set, get) => {
  const uploading = new Map<string, AbortController>(); // 等图片、文件传完才说的那一句：按停止就不等了
  const taken = new Map<string, number>(); // 各条对话收下的是第几次读：先发的后到时不要，免得把换好的回答又盖回旧的
  const thread = (conversationId: string) => get().threads[conversationId] ?? emptyThread;
  const patch = (conversationId: string, change: Partial<ThreadState>) =>
    set((state) => ({ threads: { ...state.threads, [conversationId]: { ...(state.threads[conversationId] ?? emptyThread), ...change } } }));
  const patchLive = (conversationId: string, change: Partial<LiveTurn> | ((live: LiveTurn) => Partial<LiveTurn>)) => {
    const live = thread(conversationId).live;
    if (live) patch(conversationId, { live: { ...live, ...(typeof change === "function" ? change(live) : change) } });
  };

  const turnAt = (conversationId: string, seq: number) => thread(conversationId).turns.find((turn) => turn.seq === seq);

  // take 收下读到的一页：改动的卡片记进 useChanges，几轮并进手上的。接不上（中间隔着没读到的）就只留这一页，更早的再往前翻
  const take = (conversationId: string, page: Pick<TurnPage, "turns" | "answering" | "next_before">, read: number) => {
    learnFrom(page.turns, read);
    if (read < (taken.get(conversationId) ?? 0)) return;
    taken.set(conversationId, read);
    const { turns, live } = thread(conversationId);
    const last = turns.at(-1)?.seq ?? 0;
    const apart = page.turns.length > 0 && page.turns[0].seq > last + 1;
    patch(conversationId, {
      ...(apart ? { turns: page.turns, nextBefore: page.next_before } : { turns: mergeTurns(turns, page.turns) }),
      answering: page.answering ?? false,
      error: null,
    });
    // 没换成的说明（例如「正在答：等它答完再试」）写着时，别处把这一轮换了：说的不是现在这份了
    const revision = live && revisionOf(live.request);
    if (live?.failure && live.storedSeq !== null && revision && answerMark(turnAt(conversationId, revision.seq)) !== live.replaces) patch(conversationId, { live: null });
  };

  // rereadCards 重新读最近的一页；等着点发送的邮件不在那一页里的，单独取
  const rereadCards = async (conversationId: string) => {
    const since = nextRead();
    await get().reread(conversationId);
    const missed = waitingMails(thread(conversationId).turns).filter((mail) => (useMails.getState().known[mail.mail_id]?.read ?? 0) < since);
    await Promise.all(missed.map((mail) => useMails.getState().read(mail.mail_id)));
  };

  // settleRevision 是换回答的 settle：重新读那一轮，知道换没换就收尾，返回知道了没有
  const settleRevision = async (conversationId: string, request: RevisionRequest) => {
    await get().catchUp(conversationId, request.seq);
    const { live, error, answering } = thread(conversationId);
    if (live?.request !== request) return true;
    if (error || (live.turnChanged === null && live.failure?.kind !== "problem" && answering)) return false; // 没读到；断了、那边还在写
    const turn = turnAt(conversationId, request.seq);
    const changed = answerMark(turn) !== live.replaces;
    if (live.failure?.kind === "unsure" && !changed) return false; // 可能还没收到
    if (turn && (changesIn([turn]).length || hasWaitingMail(thread(conversationId).turns))) await rereadCards(conversationId);
    if (thread(conversationId).live !== live) return true;
    const failure = live.failure?.kind === "cut" && !changed ? ({ kind: "kept" } as const) : live.failure;
    const explain = failure?.kind === "problem" || failure?.kind === "kept";
    patch(conversationId, { live: explain ? { ...live, failure, storedSeq: request.seq, replaces: answerMark(turn) } : null });
    return true;
  };

  // settle 读新的几轮；这一轮已经存好了就用记录换掉画面上的，返回换没换。没存好（还在答、没读到）就留着画面上的
  const settle = async (conversationId: string, request: LiveRequest) => {
    const revision = revisionOf(request);
    if (revision) return settleRevision(conversationId, revision);
    await get().catchUp(conversationId);
    const live = thread(conversationId).live;
    const stored = live?.request === request ? storedTurn(thread(conversationId).turns, live) : undefined;
    if (!live || !stored) return false;
    if (live.failure?.kind === "problem" || (live.ending && !stored.ending)) {
      patch(conversationId, { live: { ...live, storedSeq: stored.seq } }); // 话和回答已经在记录里了，只留说明
    } else {
      patch(conversationId, { live: null });
    }
    letGo(live); // 图片、文件也看记录里的了
    // 这一轮改了东西、改了邮件、点了卡片、说了「刚才那段别记」：前面几轮里说同一样东西的卡片、标没标没记也变了，一起重新读。先换上记录再读，不然这一轮会摆两份
    if (request.kind === "decision") await get().rereadCard(conversationId, request.actionId);
    if (changesIn([stored]).length || hasWaitingMail(thread(conversationId).turns) || stored.remembering?.remember === false) await rereadCards(conversationId);
    return true;
  };

  // giveBack 把没发出去的那一句放回输入框：字、图片、文件、带着的那一条、单独选的那一档都照原来的，写明为什么
  const giveBack = (conversationId: string, request: LiveRequest & { kind: "message" }, message: string | null, code: string | null = null) => {
    usePictures.getState().putBack(conversationId, request.pictures);
    useFiles.getState().putBack(conversationId, request.files);
    patch(conversationId, { live: null, returned: { text: request.text, message, code }, about: request.about, nextTier: request.tier });
  };

  // attach 等这一句的图片、文件都传好，交回编号；有没传成的、主人按了停止、没有网络的，这一句不发，放回输入框，交回 null
  const attach = async (conversationId: string, request: LiveRequest & { kind: "message" }) => {
    const stop = new AbortController();
    uploading.set(conversationId, stop);
    await Promise.all([whenUploaded(usePictures, request.pictures, stop.signal), whenUploaded(useFiles, request.files, stop.signal)]);
    uploading.delete(conversationId);
    const pictures = picturesOf(request.pictures);
    const files = filesOf(request.files);
    const failed = [...pictures, ...files].some((picked) => picked.trouble !== null);
    if (failed || stop.signal.aborted) giveBack(conversationId, request, failed ? messages.chat.notAllSent : null);
    else if (globalThis.navigator?.onLine === false) giveBack(conversationId, request, messages.common.offline);
    else return { attachments: pictures.flatMap((picture) => picture.attachmentId ?? []), files: files.flatMap((file) => file.uploaded?.file_id ?? []) };
    return null;
  };

  // recover 在连接断了以后隔一会儿看一次，直到这一轮存好；不知道收到没有的，查过几次都没有就让主人能重发（接着看，存好了照样换上）
  const recover = async (conversationId: string, request: LiveRequest) => {
    let absent = 0;
    for (let waited = 0; waited < recoverForMillis; waited += recoverEveryMillis) {
      await new Promise((resolve) => setTimeout(resolve, recoverEveryMillis));
      const live = thread(conversationId).live;
      if (!live || live.request !== request || live.answering) return; // 收起来了、重发了、又说了别的
      if (await settle(conversationId, request)) return;
      const { error, answering } = thread(conversationId);
      if (!error && !answering) absent++; // 读到了记录、里面没有，也没有在答（没网时读不到，不算查过）
      if (live.failure?.kind !== "unsure" || absent < absentChecks) continue;
      if (revisionOf(request)) { // 查清了：没换，要的话再点一次，不用接着看
        patchLive(conversationId, (now) => ({ failure: { kind: "kept" }, storedSeq: revisionOf(now.request)?.seq ?? null }));
        return;
      }
      patchLive(conversationId, { notSent: true });
    }
    const live = thread(conversationId).live;
    if (live?.request === request && live.failure?.kind === "unsure") patchLive(conversationId, { notSent: true }); // 一直没查成（没网）
  };

  // run 开一轮（说一句、点卡片、换最后一轮的回答），收事件流，答完以服务端存的记录为准；交回流刚结束时的样子。wasUnsure：上次断了、不知道收到没有的那句，再发一次
  const run = async (conversationId: string, request: LiveRequest, wasUnsure = false) => {
    letGo(thread(conversationId).live, request);
    if (thread(conversationId).aside) await get().load(conversationId); // 停在以前的一段：先回到最新的，回答接在那里
    patch(conversationId, {
      returned: null,
      live: { request, blocks: [], thinking: null, turnId: null, answering: true, ending: null, failure: null, notSent: false, storedSeq: null,
        sinceSeq: thread(conversationId).turns.at(-1)?.seq ?? 0, stopping: false,
        replaces: answerMark(turnAt(conversationId, revisionOf(request)?.seq ?? 0)), turnChanged: null },
    });
    let accepted = false;
    const onEvent = (event: ChatEvent) => {
      if (event.type === "thinking") return patchLive(conversationId, { thinking: { label: event.label ?? "", seconds: event.elapsed_seconds ?? 0, at: Date.now() } });
      if (thread(conversationId).live?.thinking) patchLive(conversationId, { thinking: null }); // 来了别的事件就是想完了
      switch (event.type) {
        case "started":
          accepted = true;
          if (request.kind === "decision") set((state) => ({ decided: { ...state.decided, [cardKey(conversationId, request.actionId)]: true } }));
          patchLive(conversationId, { turnId: event.turn_id ?? null });
          if (thread(conversationId).live?.stopping) void get().stop(conversationId); // 还没拿到编号时就按了停止
          return;
        case "done":
          patchLive(conversationId, { ending: event.status === "completed" || !event.status ? null : event.status, turnChanged: event.turn_changed ?? null });
          return;
        case "failed":
          patchLive(conversationId, { failure: { kind: "problem", message: event.message ?? "", code: event.code ?? null }, turnChanged: event.turn_changed ?? null });
          return;
        default:
          patchLive(conversationId, (live) => ({ blocks: applyEvent(live.blocks, event) }));
          if (event.change || event.event_group) { // 别的页（日历、账目……）可能正开着
            useChanges.getState().learn(event.event_group?.items ?? [event.change as Change], nextRead());
            useChanges.getState().announce();
          }
          if (event.type === "receipt" && event.receipt?.receipt) useReceipts.getState().learn([event.receipt.receipt], nextRead());
          if (event.type === "mail" && event.mail) { // 旧的几版在前面几轮里
            const mail = event.mail;
            useMails.getState().learn([mail], nextRead());
            patch(conversationId, {
              turns: thread(conversationId).turns.map((turn) => {
                const reply = supersede(turn.reply, mail);
                return reply === turn.reply ? turn : { ...turn, reply };
              }),
            });
            void useAccount.getState().refresh();
          }
          if (event.type === "confirmation") void useAccount.getState().refresh(); // 「等你处理」多了一件
      }
    };
    try {
      if (request.kind === "message") {
        const attached = await attach(conversationId, request);
        if (!attached) return null;
        const { attachments, files } = attached;
        const about = request.about && { kind: request.about.kind, id: request.about.id, occurrence_start: request.about.occurrence_start };
        await sendMessageStream(conversationId, { text: request.text, ...(attachments.length && { attachments }), ...(files.length && { files }), ...(about && { about }), ...(request.tier && { tier: request.tier }) }, onEvent);
      } else if (request.kind !== "decision") {
        await reviseStream(conversationId, request, onEvent);
      } else {
        await decideStream(conversationId, request.actionId, { decision: request.confirm ? "confirm" : "cancel" }, onEvent);
      }
    } catch (failure) {
      // 再发时服务端说上一句还在答：多半就是上次那句，它收到了
      const code = problemOf(failure)?.code ?? null;
      const lost = failure instanceof StreamCutError || (wasUnsure && code === "conflict");
      if (request.kind === "message" && !accepted && !lost) { // 服务端说不行：这一句放回输入框，照原来选的摆着，不自己换；说了是哪一张图、哪一份文件的，标在那一个上
        const problems = fieldProblemsOf(failure);
        const reject = (keys: string[], at: string, mark: (key: string, why: string) => void) =>
          keys.filter((key, index) => {
            const why = problems[`/${at}/${index}`];
            if (why) mark(key, why);
            return why;
          }).length;
        const refused = reject(request.pictures, "attachments", usePictures.getState().reject) + reject(request.files, "files", useFiles.getState().reject);
        giveBack(conversationId, request, refused ? messages.chat.notAllSent : problemMessage(failure), code);
        return null;
      }
      patchLive(conversationId, {
        failure: lost ? { kind: accepted ? "cut" : "unsure" } : { kind: "problem", message: problemMessage(failure), code },
        notSent: !accepted && !lost,
      });
    }
    patchLive(conversationId, { answering: false, thinking: null });
    const ended = thread(conversationId).live;
    // 点卡片没点成：把那张卡片重新取一次，看它现在怎样（收下了的由 settle 取）
    if (request.kind === "decision" && !accepted) await get().rereadCard(conversationId, request.actionId);
    // 收下了的这一轮以服务端存的为准（含工具和卡片）：接着读新的几轮，不知道收到没有的也去查；没收下的那句留着，可以重发。
    // 换回答的没收下也读：说不行多半是那一轮在别处变了
    if (accepted || !thread(conversationId).live?.notSent || revisionOf(request)) {
      const settled = await settle(conversationId, request);
      const { live, error } = thread(conversationId);
      // 断了的隔一会儿看一次；答完了、只是这一下没读到的也是，读到就换上
      if (!settled && (live?.failure?.kind === "cut" || live?.failure?.kind === "unsure" || (accepted && error))) void recover(conversationId, request);
    }
    void useConversations.getState().load();
    setTimeout(() => void useConversations.getState().load(), titleRecheckMillis);
    return ended;
  };

  return {
    threads: {},
    decided: {},
    reopening: {},
    cardTroubles: {},

    load: async (conversationId) => {
      const read = nextRead();
      try {
        const page = await listTurns(conversationId, { blocks });
        learnFrom(page.turns, read);
        taken.set(conversationId, Math.max(read, taken.get(conversationId) ?? 0));
        patch(conversationId, { turns: page.turns, nextBefore: page.next_before, aside: false, answering: page.answering ?? false, loaded: true, missing: false, error: null });
      } catch (failure) {
        if (problemOf(failure)?.code === "not_found") {
          patch(conversationId, { loaded: true, missing: true });
        } else {
          patch(conversationId, { loaded: true, error: problemMessage(failure) });
        }
      }
    },

    // openAt 读到第 seq 轮：最新的一页里就有的照平常；隔得远的只读那一轮附近的一页，后面的等主人点「回到最新的」再读
    openAt: async (conversationId, seq) => {
      const has = () => thread(conversationId).turns.some((turn) => turn.seq === seq);
      await (has() ? get().reread(conversationId) : get().load(conversationId));
      if (has() || thread(conversationId).missing || thread(conversationId).error) return;
      const read = nextRead();
      try {
        const page = await listTurns(conversationId, { before: seq + turnsAfterGoal + 1, blocks });
        if (!page.turns.some((turn) => turn.seq === seq)) return;
        learnFrom(page.turns, read);
        taken.set(conversationId, Math.max(read, taken.get(conversationId) ?? 0));
        patch(conversationId, { turns: page.turns, nextBefore: page.next_before, aside: true, answering: false, error: null });
      } catch (failure) {
        patch(conversationId, { error: problemMessage(failure) });
      }
    },

    loadOlder: async (conversationId) => {
      const current = thread(conversationId);
      if (current.nextBefore === null || current.loadingOlder) return;
      patch(conversationId, { loadingOlder: true });
      const read = nextRead();
      try {
        const page = await listTurns(conversationId, { before: current.nextBefore, blocks });
        learnFrom(page.turns, read);
        const { turns, nextBefore } = thread(conversationId);
        const joined = nextBefore === current.nextBefore; // 之间从头读过了：这一页接不上，再点一次
        const older = joined ? page.turns.filter((turn) => turn.seq < (turns[0]?.seq ?? Infinity)) : [];
        patch(conversationId, { turns: [...older, ...turns], ...(joined ? { nextBefore: page.next_before } : {}), loadingOlder: false });
      } catch (failure) {
        patch(conversationId, { loadingOlder: false, error: problemMessage(failure) });
      }
    },

    // catchUp 只读手上最后一轮起新的（listTurns 的 after）：最后一轮也重读（读的时候可能还没答完），更早的不动。
    // 还没读过时读最新一页。
    // fromSeq：从哪一轮起（换过回答的那一轮后面可能又有新的了）。
    catchUp: async (conversationId, fromSeq) => {
      const current = thread(conversationId);
      const last = current.turns.at(-1);
      if (!current.loaded || !last) return get().load(conversationId);
      const read = nextRead();
      try {
        const fresh: Turn[] = [];
        let after: number | null = Math.max(Math.min(last.seq, fromSeq ?? last.seq) - 1, 0);
        let answering = false;
        while (after !== null) {
          const page: TurnPage = await listTurns(conversationId, { after, blocks });
          fresh.push(...page.turns);
          answering = page.answering;
          after = page.next_after ?? null;
        }
        take(conversationId, { turns: fresh, answering, next_before: null }, read);
        patch(conversationId, { aside: false }); // 读到最新的了
      } catch (failure) {
        patch(conversationId, { error: problemMessage(failure) });
      }
    },

    // reread 重新读最新的一页，给了 seq 的读到那一轮为止的一页：卡片上写的是现在的样子，在别处撤销了、确认了，旧的几轮也会变
    reread: async (conversationId, seq) => {
      const current = thread(conversationId);
      if (!current.loaded || !current.turns.length) return get().load(conversationId);
      const upTo = seq ?? (current.aside ? current.turns.at(-1)?.seq : undefined); // 停在以前的一段：重新读那一段
      const read = nextRead();
      try {
        take(conversationId, await listTurns(conversationId, upTo === undefined ? { blocks } : { before: upTo + 1, blocks }), read);
      } catch (failure) {
        patch(conversationId, { error: problemMessage(failure) });
      }
    },

    rereadCard: async (conversationId, actionId) => {
      await get().reread(conversationId, thread(conversationId).turns.find((turn) => turn.reply.some((block) => cardIn(block, actionId)))?.seq);
      void useAccount.getState().refresh(); // 处理了、过期了：「等你处理」少一件
    },

    // reopen 是过期的卡片上点了「再来一次」：同一张卡片重新等确认，什么都还没做
    reopen: async (conversationId, actionId) => {
      const key = cardKey(conversationId, actionId);
      if (get().reopening[key]) return; // 连点两下
      set((state) => ({ reopening: { ...state.reopening, [key]: true }, cardTroubles: without(state.cardTroubles, key) }));
      const trouble = (found: StepTrouble) => set((state) => ({ cardTroubles: { ...state.cardTroubles, [key]: found } }));
      try {
        const card = await retryConfirmation(conversationId, actionId);
        const renew = <T extends ReplyBlock | LiveBlock>(block: T): T => (cardIn(block, actionId) ? { ...block, confirmation: card } : block);
        const { turns, live } = thread(conversationId);
        patch(conversationId, {
          turns: turns.map((turn) => (turn.reply.some((block) => cardIn(block, actionId)) ? { ...turn, reply: turn.reply.map(renew) } : turn)),
          live: live && { ...live, blocks: live.blocks.map(renew) },
        });
        set((state) => ({ decided: without(state.decided, key) }));
        void useAccount.getState().refresh(); // 又在等你处理了
      } catch (failure) {
        trouble(problemOf(failure) ? { kind: "problem", message: problemMessage(failure) } : { kind: "unsure" });
        await get().recheckCard(conversationId, actionId);
      } finally {
        set((state) => ({ reopening: without(state.reopening, key) }));
      }
    },

    // recheckCard 重新取那张卡片。「再来一次」没收到回答的，取到了就知道做成没有；取不到就留着原来的说明
    recheckCard: async (conversationId, actionId) => {
      const key = cardKey(conversationId, actionId);
      await get().rereadCard(conversationId, actionId);
      if (thread(conversationId).error || get().cardTroubles[key]?.kind !== "unsure") return;
      const card = thread(conversationId).turns.flatMap((turn) => turn.reply).find((block) => cardIn(block, actionId))?.confirmation;
      set((state) => ({ cardTroubles: card?.can_retry ? { ...state.cardTroubles, [key]: { kind: "notDone" } } : without(state.cardTroubles, key) }));
    },

    start: async (incognito, tier, draft) => {
      const reuse = draft && (tier && tier !== knownTier(draft.tier) ? updateConversation(draft.conversation_id, { tier }) : draft);
      const conversation = await (reuse ?? createConversation({ incognito, ...(tier && { tier }) }));
      useConversations.getState().upsert(conversation);
      patch(conversation.conversation_id, { loaded: true });
      return conversation;
    },

    askAbout: (conversationId, about) => patch(conversationId, { about }),

    pickNextTier: (conversationId, tier) => patch(conversationId, { nextTier: tier }),

    // 说一句：带着的那一条、单独选的那一档只管这一句
    send: async (conversationId, text, { about = null, tier = null } = {}) => {
      patch(conversationId, { about: null, nextTier: null });
      await run(conversationId, { kind: "message", text, pictures: usePictures.getState().take(conversationId), files: useFiles.getState().take(conversationId), about, tier });
    },

    // revise 换最后一轮的回答（重新回答、接着写）。交回是不是停下了、原来的还在（出错的说明在 live 里）
    revise: async (conversationId, request) => {
      if (thread(conversationId).live?.answering) return false; // 连点两下
      const ended = await run(conversationId, request);
      return ended?.ending === "cancelled" && ended.turnChanged === false;
    },

    decide: async (conversationId, actionId, confirm) => void (await run(conversationId, { kind: "decision", actionId, confirm })),

    retry: async (conversationId) => {
      const live = thread(conversationId).live;
      if (!live) return;
      const unsure = live.failure?.kind === "unsure";
      if (unsure && (await settle(conversationId, live.request))) return; // 再查一遍：其实收到了，不重发
      await run(conversationId, { ...live.request }, unsure); // 换一份：还在等上一次的（recover）看到不是同一次就停
    },

    stop: async (conversationId) => {
      const live = thread(conversationId).live;
      const waiting = uploading.get(conversationId);
      if (waiting) return waiting.abort(); // 还没传完：话不发了，放回输入框
      if (live?.answering && !live.turnId) patchLive(conversationId, { stopping: true });
      if (live?.turnId) {
        await stopTurn(conversationId, live.turnId).catch(() => undefined); // 已经答完了也算停了
      }
    },

    dismiss: (conversationId) => {
      letGo(thread(conversationId).live);
      patch(conversationId, { live: null });
    },

    takeBack: (conversationId) => {
      const live = thread(conversationId).live;
      if (live?.request.kind === "message" && live.storedSeq === null && !live.answering) giveBack(conversationId, live.request, null);
    },

    dismissReturned: (conversationId) => patch(conversationId, { returned: null }),
  };
});
