"use client";

// 各条对话已经读到的几轮，和正在答的那一轮（live）。放在 store 里而不是组件里：新对话发出第一句后地址从 /chat/new 换成
// /chat/<编号>、切到别的页再回来，都不打断正在流回来的回答。
import { create } from "zustand";

import { createConversation, listTurns, stopTurn, uploadAttachment } from "@/api/generated/conversations/conversations";
import type { ChatEvent, ConfirmationCard, Conversation, ResearchCard, Turn, TurnPage } from "@/api/generated/model";
import { problemMessage, problemOf } from "@/api/problem";
import { decideStream, sendMessageStream, StreamCutError } from "@/api/stream";

import { useConversations } from "./conversations";

export type LiveFailure =
  | { kind: "problem"; message: string } // 服务端写好的说明（额度用完、出错……）
  | { kind: "cut" } // 服务端收下以后断了（照样会答完，重新读这条对话就能看到）
  | { kind: "unsure" }; // 还没说收下就断了：不知道收到没有，查过没有（notSent）才给重发，免得说两遍、记两笔

// 正在答的这一轮里，按发生的顺序：文字、工具（在做 / 做完）、卡片
export type LiveBlock =
  | { type: "text"; text: string }
  | { type: "tool"; callId: string; label: string; done: boolean }
  | { type: "research"; research: ResearchCard }
  | { type: "confirmation"; confirmation: ConfirmationCard };

// 这一轮是怎么来的：说一句（可以带图），或者在确认卡片上点了确认 / 取消
export type LiveRequest = { kind: "message"; text: string; image: File | null } | { kind: "decision"; actionId: string; confirm: boolean };

export interface LiveTurn {
  request: LiveRequest;
  imageURL: string | null;
  blocks: LiveBlock[];
  turnId: string | null; // started 之后才有，停止时用
  answering: boolean;
  ending: "incomplete" | "cancelled" | null; // 不是正常答完时怎么结束的
  failure: LiveFailure | null;
  notSent: boolean; // 服务端没收下（上传失败、额度用完、上一句还在答……），或者断了以后查过、记录里没有：可以重发
  settled: boolean; // 已经读回服务端存的记录：只剩出错 / 没说完的说明
  sinceSeq: number; // 说这句之前手上最后一轮的编号：读回来的记录里比它新的才可能是这一轮
  stopping: boolean; // 按了停止：还在上传、还没拿到编号的，等能停时马上停
}

export interface ThreadState {
  turns: Turn[]; // 旧的在前
  nextBefore: number | null; // 再往前翻时带的 before；null = 到头了
  loaded: boolean;
  missing: boolean; // 这条对话不在了（删了 / 不是自己的）
  error: string | null;
  loadingOlder: boolean;
  live: LiveTurn | null;
}

const emptyThread: ThreadState = { turns: [], nextBefore: null, loaded: false, missing: false, error: null, loadingOlder: false, live: null };

// 连接断了以后，隔多久看一次这一轮存好了没有、最多看多久（服务端照样会答完）
const recoverEveryMillis = 5000;
const recoverForMillis = 10 * 60_000;
// 不知道收到没有的，查到几次都没有才说没发出去（刚收到的可能还在答，答完才有记录；这时重发服务端会说上一句还在答，也不会答两遍）
const absentChecks = 2;

// 起标题是后台做的，第一轮答完后过一会儿才有：答完时读一次列表，过一会儿再读一次
const titleRecheckMillis = 8000;

// 一个事件落到这一轮的几块上（不认识的事件跳过：契约说以后会加）
function applyEvent(blocks: LiveBlock[], event: ChatEvent): LiveBlock[] {
  switch (event.type) {
    case "text": {
      const last = blocks[blocks.length - 1];
      if (last?.type === "text") return [...blocks.slice(0, -1), { type: "text", text: last.text + (event.text ?? "") }];
      return [...blocks, { type: "text", text: event.text ?? "" }];
    }
    case "tool_started":
      return [...blocks, { type: "tool", callId: event.call_id ?? "", label: event.label ?? "", done: false }];
    case "tool_finished":
      return blocks.map((block) => (block.type === "tool" && block.callId === event.call_id ? { ...block, done: true } : block));
    case "research":
      return event.research ? [...blocks, { type: "research", research: event.research }] : blocks;
    case "confirmation":
      return event.confirmation ? [...blocks, { type: "confirmation", confirmation: event.confirmation }] : blocks;
    default:
      return blocks;
  }
}

// 读回来的记录里有没有这一轮：说了话的按原话认，点卡片的按新的一轮认（同一条对话里别处也可能在说）
function storedTurn(turns: Turn[], live: LiveTurn): Turn | undefined {
  const { request } = live;
  return turns.find((turn) => turn.seq > live.sinceSeq && (request.kind === "decision" || turn.said === request.text));
}

interface ChatState {
  threads: Record<string, ThreadState>;
  decided: Record<string, true>; // 点过确认 / 取消、服务端收下了的操作：卡片不再能点
  load: (conversationId: string) => Promise<void>;
  loadOlder: (conversationId: string) => Promise<void>;
  catchUp: (conversationId: string) => Promise<void>;
  start: (incognito: boolean) => Promise<Conversation>;
  send: (conversationId: string, text: string, image: File | null) => Promise<void>;
  decide: (conversationId: string, actionId: string, confirm: boolean) => Promise<void>;
  retry: (conversationId: string) => Promise<void>;
  stop: (conversationId: string) => Promise<void>;
  dismiss: (conversationId: string) => void;
}

export const useChat = create<ChatState>((set, get) => {
  const thread = (conversationId: string) => get().threads[conversationId] ?? emptyThread;
  const patch = (conversationId: string, change: Partial<ThreadState>) =>
    set((state) => ({ threads: { ...state.threads, [conversationId]: { ...(state.threads[conversationId] ?? emptyThread), ...change } } }));
  const patchLive = (conversationId: string, change: Partial<LiveTurn> | ((live: LiveTurn) => Partial<LiveTurn>)) => {
    const live = thread(conversationId).live;
    if (live) patch(conversationId, { live: { ...live, ...(typeof change === "function" ? change(live) : change) } });
  };

  // settle 读新的几轮；这一轮已经存好了就用记录换掉画面上的，返回换没换。没存好（还在答、没读到）就留着画面上的
  const settle = async (conversationId: string, request: LiveRequest) => {
    await get().catchUp(conversationId);
    const live = thread(conversationId).live;
    if (!live || live.request !== request || !storedTurn(thread(conversationId).turns, live)) return false;
    if (live.failure?.kind === "problem" || live.ending) {
      patch(conversationId, { live: { ...live, settled: true } }); // 话和回答已经在记录里了，只留说明
    } else {
      if (live.imageURL) URL.revokeObjectURL(live.imageURL);
      patch(conversationId, { live: null });
    }
    return true;
  };

  // recover 在连接断了以后隔一会儿看一次，直到这一轮存好；不知道收到没有的，查过几次都没有就让主人能重发（接着看，存好了照样换上）
  const recover = async (conversationId: string, request: LiveRequest) => {
    let absent = 0;
    for (let waited = 0; waited < recoverForMillis; waited += recoverEveryMillis) {
      await new Promise((resolve) => setTimeout(resolve, recoverEveryMillis));
      const live = thread(conversationId).live;
      if (!live || live.request !== request || live.answering) return; // 收起来了、重发了、又说了别的
      if (await settle(conversationId, request)) return;
      if (!thread(conversationId).error) absent++; // 读到了记录、里面没有（没网时读不到，不算查过）
      if (live.failure?.kind === "unsure" && absent >= absentChecks) patchLive(conversationId, { notSent: true });
    }
    const live = thread(conversationId).live;
    if (live?.request === request && live.failure?.kind === "unsure") patchLive(conversationId, { notSent: true }); // 一直没查成（没网）
  };

  // run 开一轮（说一句或点卡片），收事件流，答完以服务端存的记录为准。wasUnsure：上次断了、不知道收到没有的那句，再发一次
  const run = async (conversationId: string, request: LiveRequest, wasUnsure = false) => {
    const previous = thread(conversationId).live;
    const image = request.kind === "message" ? request.image : null;
    const reuse = previous?.request.kind === "message" && previous.request.image === image && previous.imageURL;
    if (previous?.imageURL && !reuse) URL.revokeObjectURL(previous.imageURL);
    const imageURL = image ? (reuse ? previous.imageURL : URL.createObjectURL(image)) : null;
    patch(conversationId, {
      live: { request, imageURL, blocks: [], turnId: null, answering: true, ending: null, failure: null, notSent: false, settled: false,
        sinceSeq: thread(conversationId).turns.at(-1)?.seq ?? 0, stopping: false },
    });
    let accepted = false;
    const onEvent = (event: ChatEvent) => {
      switch (event.type) {
        case "started":
          accepted = true;
          if (request.kind === "decision") set((state) => ({ decided: { ...state.decided, [request.actionId]: true } }));
          patchLive(conversationId, { turnId: event.turn_id ?? null });
          if (thread(conversationId).live?.stopping) void get().stop(conversationId); // 还没拿到编号时就按了停止
          return;
        case "done":
          patchLive(conversationId, { ending: event.status === "completed" || !event.status ? null : event.status });
          return;
        case "failed":
          patchLive(conversationId, { failure: { kind: "problem", message: event.message ?? "" } });
          return;
        default:
          patchLive(conversationId, (live) => ({ blocks: applyEvent(live.blocks, event) }));
      }
    };
    try {
      if (request.kind === "message") {
        const attachment = request.image ? (await uploadAttachment(conversationId, request.image)).attachment_id : null;
        if (thread(conversationId).live?.stopping) { // 图还没传完就按了停止：话不发了
          patchLive(conversationId, { answering: false, ending: "cancelled" });
          return;
        }
        await sendMessageStream(conversationId, { text: request.text, attachment }, onEvent);
      } else {
        await decideStream(conversationId, request.actionId, { decision: request.confirm ? "confirm" : "cancel" }, onEvent);
      }
    } catch (failure) {
      // 再发时服务端说上一句还在答：多半就是上次那句，它收到了
      const lost = failure instanceof StreamCutError || (wasUnsure && problemOf(failure)?.code === "conflict");
      patchLive(conversationId, {
        failure: lost ? { kind: accepted ? "cut" : "unsure" } : { kind: "problem", message: problemMessage(failure) },
        notSent: !accepted && !lost,
      });
    }
    patchLive(conversationId, { answering: false });
    // 收下了的这一轮以服务端存的为准（含工具和卡片）：接着读新的几轮，不知道收到没有的也去查；没收下的那句留着，可以重发
    if (accepted || !thread(conversationId).live?.notSent) {
      const settled = await settle(conversationId, request);
      const kind = thread(conversationId).live?.failure?.kind;
      if (!settled && (kind === "cut" || kind === "unsure")) void recover(conversationId, request);
    }
    void useConversations.getState().load();
    setTimeout(() => void useConversations.getState().load(), titleRecheckMillis);
  };

  return {
    threads: {},
    decided: {},

    load: async (conversationId) => {
      try {
        const page = await listTurns(conversationId);
        patch(conversationId, { turns: page.turns, nextBefore: page.next_before, loaded: true, missing: false, error: null });
      } catch (failure) {
        if (problemOf(failure)?.code === "not_found") {
          patch(conversationId, { loaded: true, missing: true });
        } else {
          patch(conversationId, { loaded: true, error: problemMessage(failure) });
        }
      }
    },

    loadOlder: async (conversationId) => {
      const current = thread(conversationId);
      if (current.nextBefore === null || current.loadingOlder) return;
      patch(conversationId, { loadingOlder: true });
      try {
        const page = await listTurns(conversationId, { before: current.nextBefore });
        patch(conversationId, { turns: [...page.turns, ...thread(conversationId).turns], nextBefore: page.next_before, loadingOlder: false });
      } catch (failure) {
        patch(conversationId, { loadingOlder: false, error: problemMessage(failure) });
      }
    },

    // catchUp 只读手上最后一轮起新的（listTurns 的 after）：最后一轮也重读（读的时候可能还没答完），更早的不动。
    // 还没读过时读最新一页。
    catchUp: async (conversationId) => {
      const current = thread(conversationId);
      const last = current.turns.at(-1);
      if (!current.loaded || !last) return get().load(conversationId);
      try {
        const fresh: Turn[] = [];
        let after: number | null = Math.max(last.seq - 1, 0);
        while (after !== null) {
          const page: TurnPage = await listTurns(conversationId, { after });
          fresh.push(...page.turns);
          after = page.next_after ?? null;
        }
        const now = thread(conversationId);
        const kept = now.turns.filter((turn) => turn.seq < last.seq);
        const same = !now.error && fresh.length === now.turns.length - kept.length && JSON.stringify(fresh) === JSON.stringify(now.turns.slice(kept.length));
        if (!same) patch(conversationId, { turns: [...kept, ...fresh], error: null }); // 没有新的就不动：不重画、不滚动
      } catch (failure) {
        patch(conversationId, { error: problemMessage(failure) });
      }
    },

    start: async (incognito) => {
      const conversation = await createConversation({ incognito });
      useConversations.getState().upsert(conversation);
      patch(conversation.conversation_id, { loaded: true });
      return conversation;
    },

    send: (conversationId, text, image) => run(conversationId, { kind: "message", text, image }),

    decide: (conversationId, actionId, confirm) => run(conversationId, { kind: "decision", actionId, confirm }),

    retry: async (conversationId) => {
      const live = thread(conversationId).live;
      if (!live) return;
      const unsure = live.failure?.kind === "unsure";
      if (unsure && (await settle(conversationId, live.request))) return; // 再查一遍：其实收到了，不重发
      await run(conversationId, { ...live.request }, unsure); // 换一份：还在等上一次的（recover）看到不是同一次就停
    },

    stop: async (conversationId) => {
      const live = thread(conversationId).live;
      if (live?.answering && !live.turnId) patchLive(conversationId, { stopping: true });
      if (live?.turnId) {
        await stopTurn(conversationId, live.turnId).catch(() => undefined); // 已经答完了也算停了
      }
    },

    dismiss: (conversationId) => {
      const live = thread(conversationId).live;
      if (live?.imageURL) URL.revokeObjectURL(live.imageURL);
      patch(conversationId, { live: null });
    },
  };
});
