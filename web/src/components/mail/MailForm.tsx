"use client";

// 主人直接改字：收件人、抄送、标题、正文。存了是新的一版，不会发。他写的放在 store 里：卡片重画、离开再回来都还在；
// 别处先改了的，两份都给他看，由他选。
import { Plus, X } from "lucide-react";
import { useTranslations } from "next-intl";
import { useState } from "react";

import type { Mail } from "@/api/generated/model";
import { showToast } from "@/components/overlay";
import { Banner, Button, Failure, Field, FieldError, IconButton, Spinner } from "@/components/ui";
import { addressesOf, addressProblem, changedElsewhere, listOf, textOf, type AddressField, type MailDraft } from "@/stores/mailDraft";
import { useMails } from "@/stores/mails";

import { MailTroubleNote } from "./MailTroubleNote";

function AddressRows({ field, draft, mail, busy }: { field: AddressField; draft: MailDraft; mail: Mail; busy: boolean }) {
  const t = useTranslations("mails");
  const rows = listOf(draft, mail, field);
  const shown = rows.length ? rows : field === "to" ? [""] : [];
  const change = (next: string[]) => useMails.getState().touch(mail.mail_id, { [field]: next });
  const [added, setAdded] = useState(false); // 点了「加一个」：光标进到新的那一行
  return (
    <fieldset className="field mail-addresses">
      <legend>{t(field)}</legend>
      {shown.map((address, row) => {
        const problem = addressProblem(draft, mail, field, row);
        return (
          <div key={row}>
            <div className="mail-address">
              <input
                className={problem ? "input invalid" : "input"}
                inputMode="email"
                autoCapitalize="none"
                autoCorrect="off"
                autoComplete="off"
                spellCheck={false}
                autoFocus={added && row === shown.length - 1}
                aria-label={t("addressAt", { field: t(field), at: row + 1 })}
                aria-invalid={!!problem}
                value={address}
                disabled={busy}
                onChange={(event) => change(shown.map((old, index) => (index === row ? event.target.value : old)))}
              />
              {(shown.length > 1 || field === "cc") && <IconButton icon={X} muted label={t("removeAddress", { address: address || t("emptyAddress") })} onClick={() => change(shown.filter((_, index) => index !== row))} />}
            </div>
            <FieldError message={problem} />
          </div>
        );
      })}
      <FieldError message={draft.problems[`/${field}`]} />
      <div>
        <Button small kind="plain" icon={Plus} disabled={busy} onClick={() => (setAdded(true), change([...shown, ""]))}>
          {t(field === "to" ? "addTo" : "addCc")}
        </Button>
      </div>
    </fieldset>
  );
}

// 别处改成了什么：只列他也动过的那几项，没动过的框里已经是新的了
function Elsewhere({ draft, latest }: { draft: MailDraft; latest: Mail }) {
  const t = useTranslations("mails");
  const { rebase, dropDraft } = useMails.getState();
  return (
    <Banner>
      <div role="alert">{t("elsewhere.title", { label: latest.written_label })}</div>
      {changedElsewhere(draft, latest).map((field) => (
        <div key={field} className="mt-1.5">
          <div className="b">{t("elsewhere.field", { field: t(field) })}</div>
          <div className="mail-text">{field === "to" || field === "cc" ? addressesOf(latest[field]).join("\n") || t("elsewhere.none") : latest[field]}</div>
        </div>
      ))}
      <div className="mt-2 flex flex-wrap gap-2">
        <Button small onClick={() => rebase(latest.mail_id)}>
          {t("elsewhere.keepMine")}
        </Button>
        <Button small kind="plain" onClick={() => dropDraft(latest.mail_id)}>
          {t("elsewhere.useTheirs")}
        </Button>
      </div>
    </Banner>
  );
}

// 改到一半，别处点了发送、不要了：改不了了，他写的给他复制走
export function ClosedMeanwhile({ draft, mail }: { draft: MailDraft; mail: Mail }) {
  const t = useTranslations("mails");
  const mine = textOf(draft, mail, "body");
  return (
    <Banner>
      <div role="alert">{t("closed.title", { state: mail.state_label })}</div>
      {draft.touched.body !== undefined && <div className="mail-text mt-1.5">{mine}</div>}
      <div className="mt-2 flex flex-wrap gap-2">
        {draft.touched.body !== undefined && (
          <Button
            small
            onClick={() =>
              navigator.clipboard.writeText(mine).then(
                () => showToast(t("closed.copied")),
                () => showToast(t("closed.copyFailed")),
              )
            }
          >
            {t("closed.copy")}
          </Button>
        )}
        <Button small kind="plain" onClick={() => useMails.getState().dropDraft(mail.mail_id)}>
          {t("closed.dismiss")}
        </Button>
      </div>
    </Banner>
  );
}

const fieldNames = ["/to", "/cc", "/subject", "/body"];

export function MailForm({ mail, draft, onDone }: { mail: Mail; draft: MailDraft; onDone: () => void }) {
  const t = useTranslations("mails");
  const common = useTranslations("common");
  const busy = useMails((state) => state.acting[mail.mail_id] === "edit");
  const { touch, save, dropDraft } = useMails.getState();
  const stale = mail.version !== draft.base.version && !busy;
  const shownBelow = Object.keys(draft.problems).some((pointer) => fieldNames.some((name) => pointer.startsWith(name))); // 哪一项不对已经写在框下面了
  return (
    <form
      className="mail-form"
      onSubmit={(event) => {
        event.preventDefault();
        void save(mail.mail_id).then((saved) => {
          if (!saved) return;
          showToast(t("saved"));
          onDone();
        });
      }}
    >
      {stale && <Elsewhere draft={draft} latest={mail} />}
      <AddressRows field="to" draft={draft} mail={mail} busy={busy} />
      <AddressRows field="cc" draft={draft} mail={mail} busy={busy} />
      <Field label={t("subject")} error={draft.problems["/subject"]}>
        <input className="input" value={textOf(draft, mail, "subject")} disabled={busy} onChange={(event) => touch(mail.mail_id, { subject: event.target.value })} />
      </Field>
      <Field label={t("body")} error={draft.problems["/body"]}>
        <textarea className="input" autoFocus value={textOf(draft, mail, "body")} disabled={busy} onChange={(event) => touch(mail.mail_id, { body: event.target.value })} />
      </Field>
      <Failure message={shownBelow || stale ? null : draft.message} />
      <MailTroubleNote mail={mail} />
      <div className="card-acts">
        <Button small kind="solid" type="submit" disabled={busy || stale}>
          {busy && <Spinner />}
          {common("save")}
        </Button>
        <Button small kind="plain" disabled={busy} onClick={() => (dropDraft(mail.mail_id), onDone())}>
          {common("cancel")}
        </Button>
      </div>
      <p className="cap">{t("editHint")}</p>
    </form>
  );
}
