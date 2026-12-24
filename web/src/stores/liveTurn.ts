// 正在答的一轮：是怎么来的、流回来的几块、出了什么事。数据的走法在 chat.ts。
import type { AnswerTier, Change, ChatEvent, CitedSource, ConfirmationCard, EventGroup, Mail, MemoryCard, ReceiptCard, ReplyBlock, ResearchCard, SourcesKind, Turn, TurnAbout } from "@/api/generated/model";

import messages from "../../messages/zh.json";

import { canAskDaily } from "./tiers";

export type LiveFailure =
  | { kind: "problem"; message: string; code: string | null } // 服务端写好的说明（额度用完、出错……），code 决定给哪个下一步
  | { kind: "cut" } // 服务端收下以后断了（照样会答完，重新读这条对话就能看到）
  | { kind: "unsure" } // 还没说收下就断了：不知道收到没有，查过没有（notSent）才给重发，免得说两遍、记两笔
  | { kind: "kept" }; // 换回答的时候断了，查过了：没有换，原来的还在

// 正在答的这一轮里，按发生的顺序：文字、工具（在做 / 做完）、卡片，最后是出处
export type LiveBlock =
  | { type: "text"; text: string }
  | { type: "tool"; callId: string; label: string; done: boolean }
  | { type: "research"; research: ResearchCard }
  | { type: "confirmation"; confirmation: ConfirmationCard }
  | { type: "change"; change: Change }
  | { type: "event_group"; event_group: EventGroup } // 连着记的几条日程，一张卡片
  | { type: "receipt"; receipt: ReceiptCard }
  | { type: "memory"; memory: MemoryCard }
  | { type: "mail"; mail: Mail }
  | { type: "sources"; sources: CitedSource[]; kind?: SourcesKind; label?: string };

// 正在想：服务端隔几秒报一次想了多久，at 是收到的时刻，中间从它接着数
export interface ThinkingSpan {
  label: string;
  seconds: number;
  at: number;
}

// 换最后一轮的回答：重新回答（tier：换哪一档来答，不填照原来的），或者接着写到上限停下的
export type RevisionRequest = { kind: "regenerate" | "continue"; seq: number; tier?: AnswerTier };

// 这一轮是怎么来的：说一句（可以带图片、文件，可以带着一条日程、一笔账……问），在确认卡片上点了确认 / 取消，或者换最后一轮的回答
export type LiveRequest =
  | { kind: "message"; text: string; pictures: string[]; files: string[]; about: TurnAbout | null; tier: AnswerTier | null } // pictures、files：带的图片、文件，按顺序（usePictures、useFiles 里的 key）；tier：只有这一句用哪一档，null = 照这条对话的
  | { kind: "decision"; actionId: string; confirm: boolean }
  | RevisionRequest;

export interface LiveTurn {
  request: LiveRequest;
  blocks: LiveBlock[];
  thinking: ThinkingSpan | null; // 现在正在想；来了别的事件就是想完了
  turnId: string | null; // started 之后才有，停止时用
  answering: boolean;
  ending: "incomplete" | "cancelled" | null; // 不是正常答完时怎么结束的
  failure: LiveFailure | null;
  notSent: boolean; // 服务端没收下（换回答、点卡片的：额度用完、上一句还在答……；说一句的放回输入框，不留在这里），或者断了以后查过、记录里没有：可以重发
  storedSeq: number | null; // 已经读回服务端存的记录，是哪一轮：话和回答看记录里的，这里只剩出错的说明；null = 还没有
  sinceSeq: number; // 说这句之前手上最后一轮的编号：读回来的记录里比它新的才可能是这一轮
  stopping: boolean; // 按了停止：还没拿到编号的，等能停时马上停
  replaces: string; // 换回答的：手上原来那份的记号（answerMark），读回来不一样就是换了
  turnChanged: boolean | null; // 换回答的：服务端说存着的这一轮变了没有；null = 还没说
}

export const revisionOf = (request: LiveRequest): RevisionRequest | null => (request.kind === "regenerate" || request.kind === "continue" ? request : null);

// answerMark 认一轮的回答是哪一份：换过（重新回答、接着写，在哪台设备上都算）就不一样；卡片上的样子变了不算
export const answerMark = (turn: Turn | undefined) => `${turn?.answered_at ?? ""}/${turn?.versions ?? 0}`;

// draftOf 是要显示的新写的几块；null = 显示原来的回答：服务端还没说收下，没换成，或者一个字都没写就断了
export function draftOf(live: LiveTurn | null | undefined): LiveBlock[] | null {
  if (!live || live.storedSeq !== null || live.turnId === null || live.turnChanged === false) return null;
  return live.answering || live.blocks.length ? live.blocks : null;
}

// canRevise 判断画面上能不能给「重新回答」「接着写」：正在答、有一句还没发出去、正在查上一次换成没有的时候都不给
export function canRevise(live: LiveTurn | null): boolean {
  if (!live) return true;
  if (live.answering) return false;
  return live.storedSeq !== null || (revisionOf(live.request) !== null && (live.failure?.kind === "problem" || live.notSent));
}

// dailyRetry 是出错以后可以改用日常重新回答的那一轮（编号）：说的那一句答到一半难题停了，或者重新回答时难题不给用；没有就是 null
export function dailyRetry(live: LiveTurn | null): number | null {
  if (!live || live.answering || live.failure?.kind !== "problem" || !canAskDaily(live.failure.code)) return null;
  if (live.request.kind === "message") return live.storedSeq;
  return live.request.kind === "regenerate" ? live.request.seq : null;
}

// supersede 把几块里同一封邮件更早的几版标成作废：haro 刚改出新的一版（mail），不等重新读记录，旧卡片马上不能点发送
export function supersede<T extends ReplyBlock | LiveBlock>(blocks: T[], mail: Mail): T[] {
  const older = (block: ReplyBlock | LiveBlock) => block.type === "mail" && !!block.mail && block.mail.mail_id === mail.mail_id && block.mail.version < mail.version && block.mail.state !== "superseded";
  if (!blocks.some(older)) return blocks;
  const closed = { state: "superseded", state_label: messages.mails.superseded, state_note: null, expires_at: null, expires_note: null, can_send: false, can_edit: false, can_discard: false, can_retry: false, can_delete: false };
  return blocks.map((block) => (block.type === "mail" && older(block) ? { ...block, mail: { ...block.mail, ...closed } } : block));
}

// 一个事件落到这一轮的几块上（不认识的事件跳过：契约说以后会加）
export function applyEvent(blocks: LiveBlock[], event: ChatEvent): LiveBlock[] {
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
    case "change": {
      const change = event.change;
      const shown = (block: LiveBlock) => (block.type === "change" ? [block.change] : block.type === "event_group" ? block.event_group.items : []).some((known) => known.change_id === change?.change_id);
      if (!change || blocks.some(shown)) return blocks;
      return [...blocks, { type: "change", change }];
    }
    case "event_group": { // 前面单独来过的几条、同一张更早的样子都换成它，留在第一条的位置
      const group = event.event_group;
      if (!group) return blocks;
      const inside = new Set(group.items.map((change) => change.change_id));
      const replaced = (block: LiveBlock) => (block.type === "change" && inside.has(block.change.change_id)) || (block.type === "event_group" && block.event_group.group_id === group.group_id);
      const at = blocks.findIndex(replaced);
      const card: LiveBlock = { type: "event_group", event_group: group };
      return at < 0 ? [...blocks, card] : [...blocks.slice(0, at), card, ...blocks.slice(at).filter((block) => !replaced(block))];
    }
    case "receipt": { // 同一张又交了一次：换成后来的那份，不摆两张
      const receipt = event.receipt;
      if (!receipt) return blocks;
      const same = (block: LiveBlock) => block.type === "receipt" && block.receipt.receipt_id === receipt.receipt_id;
      return blocks.some(same) ? blocks.map((block) => (same(block) ? { type: "receipt", receipt } : block)) : [...blocks, { type: "receipt", receipt }];
    }
    case "memory":
      return event.memory ? [...blocks, { type: "memory", memory: event.memory }] : blocks;
    case "mail":
      return event.mail ? [...supersede(blocks, event.mail), { type: "mail", mail: event.mail }] : blocks;
    case "sources":
      return event.sources?.length ? [...blocks.filter((block) => block.type !== "sources"), { type: "sources", sources: event.sources, kind: event.sources_kind, label: event.sources_label }] : blocks;
    default:
      return blocks;
  }
}
