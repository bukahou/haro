"use client";

// 一轮下面的「别记这一轮」：那一轮不进记忆，已经从里面记下的去掉（能找回）、改过的改回去，对话还在；标着没记的能改回来。按钮上的字、做完的说明都是服务端给的。
import { Bookmark, BookmarkX } from "lucide-react";
import { useState } from "react";

import { setTurnsRemembered } from "@/api/generated/conversations/conversations";
import type { Turn } from "@/api/generated/model";
import { problemMessage } from "@/api/problem";
import { showToast } from "@/components/overlay";
import { Spinner, Tag } from "@/components/ui";
import { useChanges } from "@/stores/changes";
import { useChat } from "@/stores/chat";

export function RememberTurn({ turn, conversationId }: { turn: Pick<Turn, "seq" | "remembering">; conversationId: string }) {
  const [busy, setBusy] = useState(false);
  const { remembering } = turn;
  if (!remembering) return null; // 无痕的、不知道什么时候说的，服务端还没升级
  const { remember, label, action_label: name } = remembering;
  const toggle = async () => {
    setBusy(true);
    try {
      showToast((await setTurnsRemembered(conversationId, { seqs: [turn.seq], remember: !remember })).note);
      useChanges.getState().announce(); // 从这一轮记下的去掉了：开着的记忆页、侧栏跟着变
    } catch (failure) {
      showToast(problemMessage(failure));
    }
    await useChat.getState().reread(conversationId, turn.seq); // 没收到回答的，看它现在标没标上
    setBusy(false);
  };
  const Icon = remember ? BookmarkX : Bookmark;
  return (
    <>
      {label && <Tag>{label}</Tag>}
      <button type="button" className={remember ? "icon-btn mut" : "act"} disabled={busy} aria-label={name} title={name} onClick={() => void toggle()}>
        {busy ? <Spinner /> : <Icon size={remember ? 18 : 16} aria-hidden />}
        {!remember && name}
      </button>
    </>
  );
}
