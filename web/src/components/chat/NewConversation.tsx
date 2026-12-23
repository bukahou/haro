"use client";

// 新对话：先只有输入框（像网页版的 Claude）；发出第一句时才在服务端建这条对话，然后地址换成它的编号。
// 地址里带着 research 的，第一句接着那个调查问（从「调查」那一页点「接着问」来的）。
// 无痕 = 不进背景记录池、长期记忆也查不到它（对话本身照常保存）。
import { MessageCircle, VenetianMask } from "lucide-react";
import { useTranslations } from "next-intl";
import { useRouter, useSearchParams } from "next/navigation";
import { useCallback, useState } from "react";

import { getResearchTask } from "@/api/generated/memory/memory";
import { problemMessage } from "@/api/problem";
import { showToast } from "@/components/overlay";
import { MenuButton } from "@/components/shell/MenuButton";
import { Failure, Toggle } from "@/components/ui";
import { useApi } from "@/lib/useApi";
import { useChat } from "@/stores/chat";

import { Composer } from "./Composer";
import { EmptyThread } from "./Thread";

export function NewConversation() {
  const t = useTranslations("chat");
  const router = useRouter();
  const [incognito, setIncognito] = useState(false);
  const [busy, setBusy] = useState(false);
  const asked = Number(useSearchParams().get("research")) || null;
  const { data: research, error } = useApi(useCallback(() => (asked ? getResearchTask(asked) : Promise.resolve(null)), [asked]));
  return (
    <div className="chat solo">
      <section className="thread">
        <div className="thread-head">
          <MenuButton />
          <span className="ico n" style={{ width: 30, height: 30 }}>
            {incognito ? <VenetianMask size={16} aria-hidden /> : <MessageCircle size={16} aria-hidden />}
          </span>
          <div className="title ell">{t("new")}</div>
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
          busy={busy}
          placeholder={t("placeholder")}
          following={research?.question ?? (asked && !error ? "" : null)}
          onUnfollow={() => router.replace("/chat/new")}
          onStop={() => undefined}
          onSend={async (text, image) => {
            setBusy(true);
            try {
              const conversation = await useChat.getState().start(incognito);
              void useChat.getState().send(conversation.conversation_id, text, image, asked && !error ? { task_id: asked, question: research?.question ?? "" } : null);
              router.replace(`/chat/${conversation.conversation_id}`);
            } catch (failure) {
              showToast(problemMessage(failure));
              setBusy(false);
            }
          }}
        />
      </section>
    </div>
  );
}
