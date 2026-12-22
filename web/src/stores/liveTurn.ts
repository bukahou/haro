// 正在答的一轮：是怎么来的、流回来的几块、出了什么事。数据的走法在 chat.ts。
import type { Change, ChatEvent, ConfirmationCard, ResearchCard } from "@/api/generated/model";

export type LiveFailure =
  | { kind: "problem"; message: string } // 服务端写好的说明（额度用完、出错……）
  | { kind: "cut" } // 服务端收下以后断了（照样会答完，重新读这条对话就能看到）
  | { kind: "unsure" }; // 还没说收下就断了：不知道收到没有，查过没有（notSent）才给重发，免得说两遍、记两笔

// 正在答的这一轮里，按发生的顺序：文字、工具（在做 / 做完）、卡片
export type LiveBlock =
  | { type: "text"; text: string }
  | { type: "tool"; callId: string; label: string; done: boolean }
  | { type: "research"; research: ResearchCard }
  | { type: "confirmation"; confirmation: ConfirmationCard }
  | { type: "change"; change: Change };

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
  storedSeq: number | null; // 已经读回服务端存的记录，是哪一轮：话和回答看记录里的，这里只剩出错的说明；null = 还没有
  sinceSeq: number; // 说这句之前手上最后一轮的编号：读回来的记录里比它新的才可能是这一轮
  stopping: boolean; // 按了停止：还在上传、还没拿到编号的，等能停时马上停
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
      if (!change || blocks.some((block) => block.type === "change" && block.change.change_id === change.change_id)) return blocks;
      return [...blocks, { type: "change", change }];
    }
    default:
      return blocks;
  }
}
