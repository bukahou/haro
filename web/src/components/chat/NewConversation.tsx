"use client";

// 新对话：先只有输入框（像网页版的 Claude）；发出第一句时才在服务端建这条对话，然后地址换成它的编号。选了哪一档也是那时候才告诉服务端。
// 选了文件的先悄悄建好（draftConversations.ts）：点发送之前要看得到几页、大约多少钱，有了对话才传得上去。
// 地址里带着 about 的（从日程、账、调查、要办的那一页点「问 haro」来的），第一句带着那一条问。
// 无痕 = haro 不记、以后也查不到（对话本身照常保存）。
import { MessageCircle, VenetianMask } from "lucide-react";
import { useTranslations } from "next-intl";
import { useRouter, useSearchParams } from "next/navigation";
import { useEffect, useMemo, useState } from "react";

import type { AnswerTier } from "@/api/generated/model";
import { problemMessage, problemOf } from "@/api/problem";
import { MenuButton } from "@/components/shell/MenuButton";
import { Toggle } from "@/components/ui";
import { useChat, type ReturnedMessage } from "@/stores/chat";
import { draftKindOf, useDraftConversations, type DraftKind } from "@/stores/draftConversations";
import { useFiles } from "@/stores/files";
import { usePictures } from "@/stores/pictures";
import { newConversationTray } from "@/stores/uploadTrays";

import { aboutInQuery, readAboutName, type AboutName } from "./about";
import { Composer } from "./Composer";
import { DropToSend } from "./DropToSend";
import { useFileTray } from "./FileTray";
import { EmptyThread } from "./Thread";
import { TierPicker } from "./TierPicker";

// 选了文件：开好那一条对话，传到里面；换成（不）无痕的，改传到那一种的里面
function useFilesInDraft(kind: DraftKind) {
  const draft = useDraftConversations((state) => state.drafts[kind]);
  const astray = useFileTray(newConversationTray).some((file) => file.trouble === null && file.conversationId !== (draft?.conversation_id ?? ""));
  useEffect(() => {
    if (!astray) return;
    useDraftConversations
      .getState()
      .open(kind)
      .then(
        ({ conversation_id: id }) => useFiles.getState().aim(newConversationTray, id),
        (failure: unknown) => useFiles.getState().trays[newConversationTray]?.forEach((key) => useFiles.getState().reject(key, problemMessage(failure))),
      );
  }, [astray, kind]);
}

export function NewConversation() {
  const t = useTranslations("chat");
  const router = useRouter();
  const [incognito, setIncognito] = useState(false);
  const [busy, setBusy] = useState(false);
  const [tier, setTier] = useState<AnswerTier>("daily"); // 新对话从日常开始
  const [nextTier, setNextTier] = useState<AnswerTier | null>(null);
  const [returned, setReturned] = useState<ReturnedMessage | null>(null); // 对话没建成，第一句放回输入框
  const query = useSearchParams().toString();
  const about = useMemo(() => aboutInQuery(new URLSearchParams(query)), [query]);
  const [read, setRead] = useState<{ about: typeof about; name: AboutName }>({ about: null, name: { state: "reading" } });
  const aboutName: AboutName = read.about === about ? read.name : { state: "reading" }; // 换了一条：旧的名字不算
  useEffect(() => {
    if (about) void readAboutName(about).then((name) => setRead({ about, name }));
  }, [about]);
  useFilesInDraft(draftKindOf(incognito));
  return (
    <div className="chat solo">
      <DropToSend tray={newConversationTray}>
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
            <EmptyThread incognito={incognito} />
          </div>
        </div>
        <Composer
          tray={newConversationTray}
          busy={busy}
          placeholder={t("placeholder")}
          about={about}
          aboutName={aboutName}
          onDropAbout={() => router.replace("/chat/new")}
          onStop={() => undefined}
          tier={tier}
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
              const draft = await useDraftConversations.getState().claim(draftKindOf(incognito));
              const { conversation_id: id } = await useChat.getState().start(incognito, chosen, draft);
              usePictures.getState().carry(id); // 图从这里开始传；文件已经在里面了
              useFiles.getState().carry(id);
              useDraftConversations.getState().close(id);
              const asked = about && { ...about, label: aboutName.state === "read" ? aboutName.label : null };
              void useChat.getState().send(id, text, { about: asked, tier: change ? null : nextTier });
              router.replace(`/chat/${id}`);
            } catch (failure) {
              setReturned({ text, message: problemMessage(failure), code: problemOf(failure)?.code ?? null });
              setBusy(false);
            }
          }}
        />
      </DropToSend>
    </div>
  );
}
