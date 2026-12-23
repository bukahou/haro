"use client";

// 新对话：先只有输入框（像网页版的 Claude）；发出第一句时才在服务端建这条对话，然后地址换成它的编号。选了哪一档也是那时候才告诉服务端。
// 地址里带着 research 的，第一句接着那个调查问（从「调查」那一页点「接着问」来的）。
// 无痕 = 不进背景记录池、长期记忆也查不到它（对话本身照常保存）。
import { MessageCircle, VenetianMask } from "lucide-react";
import { useTranslations } from "next-intl";
import { useRouter, useSearchParams } from "next/navigation";
import { useCallback, useState } from "react";

import { getResearchTask } from "@/api/generated/memory/memory";
import type { AnswerTier } from "@/api/generated/model";
import { problemMessage, problemOf } from "@/api/problem";
import { MenuButton } from "@/components/shell/MenuButton";
import { Failure, Toggle } from "@/components/ui";
import { useApi } from "@/lib/useApi";
import { useChat, type ReturnedMessage } from "@/stores/chat";
import { newConversationTray, usePictures } from "@/stores/pictures";

import { Composer } from "./Composer";
import { PictureDrop } from "./PictureDrop";
import { EmptyThread } from "./Thread";
import { TierPicker } from "./TierPicker";

export function NewConversation() {
  const t = useTranslations("chat");
  const router = useRouter();
  const [incognito, setIncognito] = useState(false);
  const [busy, setBusy] = useState(false);
  const [tier, setTier] = useState<AnswerTier>("daily"); // 新对话从日常开始
  const [nextTier, setNextTier] = useState<AnswerTier | null>(null);
  const [returned, setReturned] = useState<ReturnedMessage | null>(null); // 对话没建成，第一句放回输入框
  const asked = Number(useSearchParams().get("research")) || null;
  const { data: research, error } = useApi(useCallback(() => (asked ? getResearchTask(asked) : Promise.resolve(null)), [asked]));
  return (
    <div className="chat solo">
      <PictureDrop tray={newConversationTray}>
        <div className="thread-head">
          <MenuButton />
          <span className="ico n" style={{ width: 30, height: 30 }}>
            {incognito ? <VenetianMask size={16} aria-hidden /> : <MessageCircle size={16} aria-hidden />}
          </span>
          <div className="title ell">{t("new")}</div>
          <TierPicker
            current={tier}
            onKeep={(chosen) => {
              setTier(chosen);
              setNextTier(null);
            }}
            onNext={setNextTier}
          />
          <label className="hstack sub">
            {t("incognito")}
            <Toggle on={incognito} onChange={setIncognito} label={t("incognito")} />
          </label>
        </div>
        <div className="msgs">
          <div className="msgs-inner" style={{ flex: 1 }}>
            {asked && error && <Failure message={t("followFailed", { message: error })} />}
            <EmptyThread incognito={incognito} />
          </div>
        </div>
        <Composer
          tray={newConversationTray}
          busy={busy}
          placeholder={t("placeholder")}
          following={research?.question ?? (asked && !error ? "" : null)}
          onUnfollow={() => router.replace("/chat/new")}
          onStop={() => undefined}
          nextTier={nextTier}
          onClearNextTier={() => setNextTier(null)}
          returned={returned}
          onDismissReturned={() => setReturned(null)}
          resend="keep"
          onSend={async (text, change) => {
            setBusy(true);
            setReturned(null);
            const chosen = change?.tier ?? tier;
            setTier(chosen);
            try {
              const conversation = await useChat.getState().start(incognito, chosen);
              const following = asked && !error ? { task_id: asked, question: research?.question ?? "" } : null;
              usePictures.getState().carry(conversation.conversation_id); // 图从这里开始传
              void useChat.getState().send(conversation.conversation_id, text, { research: following, tier: change ? null : nextTier });
              router.replace(`/chat/${conversation.conversation_id}`);
            } catch (failure) {
              setReturned({ text, message: problemMessage(failure), code: problemOf(failure)?.code ?? null });
              setBusy(false);
            }
          }}
        />
      </PictureDrop>
    </div>
  );
}
