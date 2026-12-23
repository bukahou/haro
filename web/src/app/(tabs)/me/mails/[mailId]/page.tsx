"use client";

// 一封邮件：从「等你处理」「发过的邮件」点进来。看全文、发送、改、再来一次；处理完的能删，写着是在哪条对话里写的。
// ?from=pending：返回去「等你处理」。
import { MailX, MessageCircle } from "lucide-react";
import { useTranslations } from "next-intl";
import { useParams, useRouter, useSearchParams } from "next/navigation";
import { Suspense, useCallback, useEffect } from "react";

import type { Mail } from "@/api/generated/model";
import { useConversationTitle } from "@/components/chat/ConversationList";
import { MailCard } from "@/components/mail/MailCard";
import { confirmDialog, showToast } from "@/components/overlay";
import { Button, Empty, Failure, Group, ListRow, Loading, Page } from "@/components/ui";
import { useRereading } from "@/lib/rereading";
import { useChanges } from "@/stores/changes";
import { useMails } from "@/stores/mails";

const listPage = "/me/mails";

// 在哪条对话里写的：语音那条删不了
function useTalk(mail: Mail) {
  const titleOf = useConversationTitle();
  if (!mail.conversation_id) return null;
  const voice = mail.conversation_id === "voice";
  return { href: `/chat/${encodeURIComponent(mail.conversation_id)}`, title: titleOf({ kind: voice ? "voice" : "chat", title: mail.conversation_title }), voice };
}

function RemoveMail({ mail }: { mail: Mail }) {
  const talk = useTalk(mail);
  const t = useTranslations("mails");
  const common = useTranslations("common");
  const router = useRouter();
  const ask = () =>
    confirmDialog({
      title: t("removeTitle"),
      body: (
        <>
          <p>{t("removeBody")}</p>
          {talk && <p className="mt-1.5">{t(talk.voice ? "removeInVoice" : "removeInTalk", { title: talk.title })}</p>}
        </>
      ),
      cancel: common("cancel"),
      confirm: common("delete"),
      run: async () => {
        if (!(await useMails.getState().remove(mail.mail_id))) return; // 说明写在卡片上
        router.replace(listPage);
        showToast(t("removed"));
      },
    });
  return (
    <Button small kind="plain" onClick={ask}>
      {t("remove")}
    </Button>
  );
}

function TalkLink({ mail }: { mail: Mail }) {
  const t = useTranslations("mails");
  const talk = useTalk(mail);
  if (!talk) return null;
  return (
    <div className="mt-3">
      <Group>
        <ListRow href={talk.href} icon={MessageCircle} tone="neutral" title={talk.title} sub={t("inConversation")} />
      </Group>
    </div>
  );
}

function MailView() {
  const t = useTranslations("mails");
  const id = decodeURIComponent(useParams<{ mailId: string }>().mailId);
  const back = useSearchParams().get("from") === "pending" ? "/pending" : listPage;
  const mail = useMails((state) => state.known[id]?.mail);
  const gone = useMails((state) => state.gone[id]);
  const error = useMails((state) => (state.gone[id] || state.troubles[id] ? undefined : state.errors[id])); // 卡片上已经写着断了的，不再写一遍
  const touched = useChanges((state) => state.touched);
  const read = useCallback(() => {
    if (!useMails.getState().acting[id]) void useMails.getState().read(id); // 正在做一步的，做完自己会看
  }, [id]);
  useEffect(read, [read, touched]);
  useRereading(read);
  return (
    <Page title={t("one")} back={back}>
      {error && (
        <div className="mb-3">
          <Failure message={error} />
        </div>
      )}
      {gone && <Empty icon={MailX}>{t("gone")}</Empty>}
      {!mail && !gone && !error && <Loading lines={5} />}
      {mail && (
        <>
          <MailCard page mail={mail} more={mail.can_delete && <RemoveMail mail={mail} />} />
          <TalkLink mail={mail} />
        </>
      )}
    </Page>
  );
}

export default function MailPage() {
  return (
    <Suspense>
      <MailView />
    </Suspense>
  );
}
