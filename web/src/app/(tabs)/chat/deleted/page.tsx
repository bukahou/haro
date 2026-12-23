"use client";

// 删掉的对话：期限以内能找回（连里面的图片、从它记下的背景一起回来），之后彻底删。写的字、期限都是服务端给的。
import { MessageCircle, Trash2, VenetianMask } from "lucide-react";
import { useTranslations } from "next-intl";
import { useRouter } from "next/navigation";
import { useState } from "react";

import { listDeletedConversations, restoreConversation } from "@/api/generated/conversations/conversations";
import type { DeletedConversation } from "@/api/generated/model";
import { problemMessage } from "@/api/problem";
import { showToast } from "@/components/overlay";
import { Button, Empty, Failure, Group, Ico, Loading, Page, Spinner } from "@/components/ui";
import { useTimeFormat } from "@/lib/format";
import { useApi } from "@/lib/useApi";
import { useChanges } from "@/stores/changes";
import { useConversations } from "@/stores/conversations";

const load = () => listDeletedConversations();

function DeletedRow({ conversation, reload }: { conversation: DeletedConversation; reload: () => Promise<boolean> }) {
  const t = useTranslations("chat");
  const time = useTimeFormat();
  const router = useRouter();
  const [busy, setBusy] = useState(false);
  const { conversation_id: id, title, incognito, deleted_at: deletedAt, until_note: until } = conversation;
  const restore = async () => {
    setBusy(true);
    try {
      useConversations.getState().upsert(await restoreConversation(id));
      useChanges.getState().announce(); // 从它记下的背景也回来了
      router.push(`/chat/${id}`);
    } catch (failure) {
      showToast(problemMessage(failure));
      await reload(); // 没收到回答的、已经彻底删了的：看现在还在不在
      setBusy(false);
    }
  };
  return (
    <div className="row" style={{ cursor: "default" }}>
      <Ico icon={incognito ? VenetianMask : MessageCircle} tone="neutral" />
      <span className="grow">
        <span className="block break-anywhere">{title ?? t("untitled")}</span>
        <span className="cap block">{[t("deletedAt", { time: time.moment(deletedAt) }), until].filter(Boolean).join(" · ")}</span>
      </span>
      <Button small disabled={busy} onClick={() => void restore()}>
        {busy && <Spinner />}
        {t("restore")}
      </Button>
    </div>
  );
}

export default function DeletedConversationsPage() {
  const t = useTranslations("chat");
  const { data, error, loading, reload } = useApi(load);
  return (
    <Page title={t("deletedTitle")} back="/me/changes" sub={data?.note}>
      {loading && <Loading />}
      <Failure message={error} />
      {data &&
        (data.conversations.length ? (
          <Group>
            {data.conversations.map((conversation) => (
              <DeletedRow key={conversation.conversation_id} conversation={conversation} reload={reload} />
            ))}
          </Group>
        ) : (
          <Empty icon={Trash2}>{t("deletedNone")}</Empty>
        ))}
    </Page>
  );
}
