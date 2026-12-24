"use client";

// 替主人发的一封：给谁、标题、全文、谁提的、几点前有效；发送、改字、不要了、再来一次，翻以前的几版。对话里的卡片和单独的那一页都是它。
// 能点什么只看接口给的 can_*；点了发送马上不能再点，断网时自己去看结果（stores/mails.ts）。
import { AlertTriangle, ArrowUp, Check, ExternalLink, History, Mail as MailIcon, MailQuestion, X, type LucideIcon } from "lucide-react";
import { useTranslations } from "next-intl";
import { useRef, useState } from "react";

import type { Mail } from "@/api/generated/model";
import { Button, Ico, Spinner, type IcoTone } from "@/components/ui";
import { useTimeFormat } from "@/lib/format";
import { webLink } from "@/lib/webLink";
import { useMails } from "@/stores/mails";

import { MailContents, needsLook } from "./MailContents";
import { ClosedMeanwhile, MailForm } from "./MailForm";
import { MailTroubleNote } from "./MailTroubleNote";
import { MailVersions } from "./MailVersions";
import { SendButton, useSendingTo } from "./SendButton";
import { useMail } from "./useMail";

// 状态以后会加新的值：没见过的用一般的样子
export const mailLooks: Record<string, { icon: LucideIcon; tone: IcoTone }> = {
  waiting: { icon: MailIcon, tone: "accent" },
  sent: { icon: Check, tone: "accent" },
  failed: { icon: AlertTriangle, tone: "danger" },
  unknown: { icon: MailQuestion, tone: "danger" },
  expired: { icon: History, tone: "neutral" },
  discarded: { icon: X, tone: "neutral" },
  superseded: { icon: History, tone: "neutral" },
};

const settledStates = ["sent", "unknown", "discarded"]; // 打开对话时已经处理完了的：正文先给几行
const longBodyChars = 500; // 全文这么长时，点发送的地方看不到上面标的

function MailActions({ mail, box, more }: { mail: Mail; box: React.RefObject<HTMLDivElement | null>; more?: React.ReactNode }) {
  const t = useTranslations("mails");
  const sendingTo = useSendingTo();
  const acting = useMails((state) => state.acting[mail.mail_id]);
  const unsure = useMails((state) => state.troubles[mail.mail_id]?.kind === "unsure");
  const { send, retry, discard, startEdit } = useMails.getState();
  const inMailbox = webLink(mail.mail_url);
  // 点了以后那几个按钮就没了：焦点放回卡片上，不然键盘要从头再走一遍
  const step = (run: Promise<boolean>) => {
    box.current?.focus({ preventScroll: true });
    void run;
  };
  if (acting === "send" || mail.state === "sending") {
    return unsure ? null : (
      <div className="hstack">
        <Spinner />
        <div className="grow">
          <div className="break-anywhere">{t("sending", { to: sendingTo(mail) })}</div>
          <div className="cap">{t("sendingHint")}</div>
        </div>
      </div>
    );
  }
  const edit = mail.can_edit && (
    <Button small disabled={!!acting} onClick={() => startEdit(mail)}>
      {t("edit")}
    </Button>
  );
  return (
    <>
      {mail.can_send && needsLook(mail) && mail.body.length > longBodyChars && (
        <button type="button" className="more mail-look" onClick={() => box.current?.scrollIntoView({ block: "start" })}>
          <ArrowUp size={14} aria-hidden />
          {t("lookAbove")}
        </button>
      )}
      <div className="card-acts">
        {mail.can_send && !acting && <SendButton key={`${mail.version}/${mail.expires_at}`} mail={mail} onSend={() => step(send(mail))} />}
        {mail.can_retry && (
          <Button small disabled={!!acting} onClick={() => step(retry(mail))}>
            {acting === "retry" && <Spinner />}
            {mail.retry_label}
          </Button>
        )}
        {edit}
        {mail.can_discard && (
          <Button small kind="plain" disabled={!!acting} onClick={() => step(discard(mail.mail_id))}>
            {acting === "discard" && <Spinner />}
            {t("discard")}
          </Button>
        )}
        {inMailbox && (
          <a className="btn sm" href={inMailbox.href} target="_blank" rel="noreferrer">
            <ExternalLink size={16} aria-hidden />
            {t(mail.state === "sent" ? "seeSent" : "checkMailbox")}
          </a>
        )}
        {more}
      </div>
      {mail.expires_note && <div className="cap">{[mail.expires_note, mail.can_send && t("final")].filter(Boolean).join("；")}</div>}
      {mail.can_retry && <div className="cap">{t("retryHint")}</div>}
    </>
  );
}

// 有了新的一版的旧卡片：只留一行，想看点开
function ReplacedMail({ mail }: { mail: Mail }) {
  const t = useTranslations("mails");
  const [open, setOpen] = useState(false);
  return (
    <div className="res-card mail-card">
      <div className="sub">
        <span>{mail.state_label}</span>
        <span> · {mail.subject}</span>{" "}
        <button type="button" className="more" onClick={() => setOpen(!open)} aria-expanded={open}>
          {t(open ? "less" : "seeThis")}
        </button>
      </div>
      {open && <MailContents mail={mail} />}
    </div>
  );
}

// page：单独的那一页（占满一行、一直给全文）；more：那一页另外给的按钮
export function MailCard({ mail: given, page = false, more }: { mail: Mail; page?: boolean; more?: React.ReactNode }) {
  const t = useTranslations("mails");
  const time = useTimeFormat();
  const mail = useMail(given);
  const draft = useMails((state) => state.drafts[mail.mail_id]);
  const acting = useMails((state) => state.acting[mail.mail_id]);
  const unsure = useMails((state) => state.troubles[mail.mail_id]?.kind === "unsure");
  const [folded] = useState(!page && settledStates.includes(mail.state)); // 看着它发出去的不收起来
  const [turnedTo, setTurnedTo] = useState<{ mail: Mail; latest: number } | null>(null); // 翻到了哪一版，那时最新的是第几版：又有新的了就回到新的
  const box = useRef<HTMLDivElement>(null);
  if (mail.state === "superseded") return <ReplacedMail mail={mail} />;
  const shown = turnedTo && turnedTo.latest === mail.version && turnedTo.mail.version < mail.version ? turnedTo.mail : mail;
  const editing = !!draft && (mail.can_edit || acting === "edit");
  const sending = acting === "send"; // 刚点了发送，接口上还写着等你点
  const look = mailLooks[sending ? (unsure ? "unknown" : "sending") : shown.state] ?? { icon: MailIcon, tone: "neutral" };
  return (
    <div className={page ? "res-card mail-card page" : "res-card mail-card"} ref={box} tabIndex={-1} role="group" aria-label={t("cardLabel", { subject: mail.subject })}>
      <div className="hstack" style={{ alignItems: "flex-start", gap: 12 }}>
        <Ico icon={look.icon} tone={look.tone} />
        <div className="grow">
          <div className="b" role="status">
            {sending ? t(unsure ? "unsureLabel" : "sendingLabel") : shown.state_label}
          </div>
          <div className="sub">
            {[mail.sent_at === null && mail.origin_label, shown.written_label, mail.sent_at !== null && t("clickedAt", { time: time.moment(mail.sent_at) })].filter(Boolean).join(" · ")}
          </div>
        </div>
      </div>
      {shown.state_note && <div className={mail.state === "waiting" ? "break-anywhere dng" : "break-anywhere"}>{shown.state_note}</div>}
      {draft && !editing && <ClosedMeanwhile draft={draft} mail={mail} />}
      {editing ? (
        <MailForm mail={mail} draft={draft} onDone={() => box.current?.focus({ preventScroll: true })} />
      ) : (
        <>
          <MailContents key={shown.version} mail={shown} folded={folded} />
          {mail.version > 1 && <MailVersions latest={mail} shown={shown} onShow={(version) => setTurnedTo({ mail: version, latest: mail.version })} />}
          <MailTroubleNote mail={mail} />
          {shown === mail && <MailActions mail={mail} box={box} more={more} />}
        </>
      )}
    </div>
  );
}
