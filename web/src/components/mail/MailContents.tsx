"use client";

// 一封邮件写了什么：发给谁（完整的地址，要留意的标在下面）、抄送、标题、回的是哪一封（谁写的、什么时候）、要看一眼的几句、全文。字都是服务端写好的。
import { TriangleAlert } from "lucide-react";
import { useTranslations } from "next-intl";
import { useState } from "react";

import type { Mail, MailRecipient } from "@/api/generated/model";
import { Banner, KV, KVRow } from "@/components/ui";
import { useTimeFormat } from "@/lib/format";
import { webLink } from "@/lib/webLink";

const dangerousMarks = ["looks_like"]; // 多半是冒充的、写错的：标得最重。以后加的种类照一般的标

// 完整的地址：放不下时先在 @ 后面换行，看得清是哪一家的
function FullAddress({ address }: { address: string }) {
  const at = address.lastIndexOf("@") + 1;
  return (
    <span className="b">
      {address.slice(0, at)}
      <wbr />
      {address.slice(at)}
    </span>
  );
}

function Recipients({ list }: { list: MailRecipient[] }) {
  return (
    <ul className="mail-recipients">
      {list.map((recipient) => (
        <li key={recipient.address}>
          <FullAddress address={recipient.address} />
          {recipient.name && <span className="sub"> {recipient.name}</span>}
          {recipient.marks.map((mark) => (
            <span key={mark.kind} className={dangerousMarks.includes(mark.kind) ? "mail-mark d" : "mail-mark"}>
              <TriangleAlert size={14} aria-hidden />
              <span>{mark.label}</span>
            </span>
          ))}
        </li>
      ))}
    </ul>
  );
}

export const needsLook = (mail: Mail) => mail.notices.length > 0 || [...mail.to, ...mail.cc].some((recipient) => recipient.marks.length > 0);

// folded：只先给几行（发过的、作废的）；等着点发送的一定给全文
export function MailContents({ mail, folded = false }: { mail: Mail; folded?: boolean }) {
  const t = useTranslations("mails");
  const time = useTimeFormat();
  const [open, setOpen] = useState(false);
  const original = webLink(mail.reply_to?.url);
  const from = mail.reply_to?.from;
  return (
    <>
      <KV>
        <KVRow label={t("to")}>
          <Recipients list={mail.to} />
        </KVRow>
        {mail.cc.length > 0 && (
          <KVRow label={t("cc")}>
            <Recipients list={mail.cc} />
          </KVRow>
        )}
        <KVRow label={t("subject")}>{mail.subject}</KVRow>
        {mail.reply_to && (
          <KVRow label={t("replyTo")}>
            {original ? (
              <a href={original.href} target="_blank" rel="noreferrer">
                {mail.reply_to.subject || t("original")}
              </a>
            ) : (
              mail.reply_to.subject || t("original")
            )}
            {from && (
              <div className="sub">
                <FullAddress address={from.address} />
                {from.name && ` ${from.name}`}
              </div>
            )}
            {mail.reply_to.sent_at && <div className="sub">{time.moment(mail.reply_to.sent_at)}</div>}
          </KVRow>
        )}
      </KV>
      {mail.notices.length > 0 && !folded && (
        <Banner>
          {mail.notices.map((notice, index) => (
            <div key={index} className="break-anywhere">
              {notice}
            </div>
          ))}
        </Banner>
      )}
      <div className="mail-body">
        <div className={folded && !open ? "mail-text folded" : "mail-text"}>{mail.body}</div>
        {folded && (
          <button type="button" className="more" onClick={() => setOpen(!open)} aria-expanded={open}>
            {t(open ? "less" : "more")}
          </button>
        )}
      </div>
    </>
  );
}
