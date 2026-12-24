"use client";

// 发过的邮件：还等着点发送的在最上面，再是过期了没发的（能再拿出来看），下面是点过发送的（发出去的、没发成的、不知道发出去没有的），新的在前。
// 点开看全文、删。
import { MailCheck } from "lucide-react";
import { useTranslations } from "next-intl";
import { useEffect } from "react";

import type { Mail } from "@/api/generated/model";
import { mailLooks } from "@/components/mail/MailCard";
import { useSendingTo } from "@/components/mail/SendButton";
import { useMail } from "@/components/mail/useMail";
import { Button, Empty, Failure, Group, ListRow, Loading, Page, SecTitle, Spinner } from "@/components/ui";
import { useTimeFormat } from "@/lib/format";
import { useRereading } from "@/lib/rereading";
import { useChanges } from "@/stores/changes";
import { useClientConfig } from "@/stores/clientConfig";
import { useMails } from "@/stores/mails";

const plainStates = ["sent", "waiting", "expired"]; // 看在哪一栏、什么图标就知道的，不用再写

function MailRow({ mail: given }: { mail: Mail }) {
  const mail = useMail(given);
  const t = useTranslations("mails");
  const time = useTimeFormat();
  const sendingTo = useSendingTo();
  const look = mailLooks[mail.state] ?? mailLooks.waiting;
  return (
    <ListRow
      top
      href={`/me/mails/${encodeURIComponent(mail.mail_id)}`}
      icon={look.icon}
      tone={look.tone}
      title={<span className="two-lines">{mail.subject}</span>}
      sub={
        <>
          <span className="block break-anywhere">{t("send", { to: sendingTo(mail) })}</span>
          <span className="block">
            {mail.sent_at ? time.moment(mail.sent_at) : (mail.expires_note ?? mail.written_label)}
            {!plainStates.includes(mail.state) && <span className={look.tone === "danger" ? "dng" : undefined}> · {mail.state_label}</span>}
          </span>
        </>
      }
    />
  );
}

function MailSection({ title, mails }: { title: string | null; mails: Mail[] }) {
  if (mails.length === 0) return null;
  return (
    <>
      {title && <SecTitle>{title}</SecTitle>}
      <Group>
        {mails.map((mail) => (
          <MailRow key={mail.mail_id} mail={mail} />
        ))}
      </Group>
    </>
  );
}

export default function MailsPage() {
  const t = useTranslations("mails");
  const max = useClientConfig((state) => state.config?.limits.mail_daily_max);
  const touched = useChanges((state) => state.touched);
  const { records, known } = useMails();
  const { open, loadOlder } = useMails.getState();
  useEffect(() => void open(), [open, touched]);
  useRereading(open);
  const mailsOf = (ids: string[]) => ids.flatMap((id) => known[id]?.mail ?? []);
  const listed = mailsOf([...(records.waiting ?? []), ...records.expired]);
  const waiting = listed.filter((mail) => mail.state === "waiting");
  const expired = listed.filter((mail) => mail.state === "expired"); // 看着它到点的，从上面挪下来
  const sent = mailsOf(records.ids).filter((mail) => mail.sent_at !== null); // 又回到等着点的，在上面
  return (
    <Page title={t("title")} back="/me" sub={max !== undefined && t("hint", { max })}>
      <Failure message={records.error} />
      {records.waiting === null && !records.error && <Loading />}
      <MailSection title={t("waiting")} mails={waiting} />
      <MailSection title={t("expired")} mails={expired} />
      <MailSection title={listed.length > 0 ? t("records") : null} mails={sent} />
      {records.waiting !== null && !waiting.length && !expired.length && !sent.length && (
        <Empty icon={MailCheck}>
          <p>{t("empty")}</p>
          <p className="mt-1.5">{t("emptyConnect")}</p>
          <div className="mt-3">
            <Button small href="/me/connectors">
              {t("toConnectors")}
            </Button>
          </div>
        </Empty>
      )}
      {records.nextBefore !== null && (
        <div className="mt-3 text-center">
          <Button small kind="plain" disabled={records.loadingOlder} onClick={() => void loadOlder()}>
            {records.loadingOlder && <Spinner />}
            {t("older")}
          </Button>
        </div>
      )}
    </Page>
  );
}
