"use client";

// 自己写的一大段（主人资料，「你」「家里」各一段）：整段写、整段改，不用拆成一条一条。交的时候两段一起交，所以先取最新的：
// 另一段照最新的原样交回；这一段刚在别处改过的不直接盖掉，两份都给他看，由他选。
import { useTranslations } from "next-intl";
import { useState } from "react";

import { getProfile, replaceProfile } from "@/api/generated/me/me";
import type { MemoryText } from "@/api/generated/model";
import { problemMessage } from "@/api/problem";
import { showToast } from "@/components/overlay";
import { Banner, Button, Failure, Field, Spinner } from "@/components/ui";
import { charsLeft } from "@/lib/charsLeft";
import { useTimeFormat } from "@/lib/format";
import { useChanges } from "@/stores/changes";

import { LongText } from "../changes/parts";

type WrittenField = "owner" | "household";
const isWrittenField = (field: string): field is WrittenField => field === "owner" || field === "household";

function WrittenForm({ field, text, onClose }: { field: WrittenField; text: MemoryText; onClose: () => void }) {
  const t = useTranslations("memory");
  const common = useTranslations("common");
  const [draft, setDraft] = useState(text.text);
  const [base, setBase] = useState(text.text); // 打开时（或者看过别处那份以后）是什么样
  const [theirs, setTheirs] = useState<string | null>(null); // 在别处改成了什么；null = 没有撞上
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const left = charsLeft(draft, text.max_chars);
  const save = async (over: string) => {
    setBusy(true);
    setError(null);
    try {
      const now = await getProfile();
      if (now[field] !== over && now[field] !== draft) {
        setTheirs(now[field]);
        setBase(now[field]);
        return;
      }
      await replaceProfile({ household: now.household, owner: now.owner, [field]: draft });
      showToast(t("written.saved"));
      useChanges.getState().announce();
      onClose();
    } catch (failure) {
      setError(problemMessage(failure));
    } finally {
      setBusy(false);
    }
  };
  return (
    <form
      className="memory-form"
      onSubmit={(event) => {
        event.preventDefault();
        void save(base);
      }}
    >
      <Field label={text.title} note={left !== null && (left < 0 ? t("charsOver", { count: -left }) : t("charsLeft", { count: left }))}>
        <textarea className="input" style={{ minHeight: 220 }} autoFocus value={draft} placeholder={t(`written.empty.${field}`)} onChange={(event) => setDraft(event.target.value)} />
      </Field>
      {theirs !== null && (
        <Banner>
          <div>{t("written.conflict")}</div>
          <div className="memory-text mt-1.5">{theirs || t("written.conflictEmpty")}</div>
          <div className="mt-2 flex flex-wrap gap-2">
            <Button small disabled={busy} onClick={() => void save(theirs)}>
              {t("written.useMine")}
            </Button>
            <Button small kind="plain" onClick={() => (setDraft(theirs), setTheirs(null))}>
              {t("written.useTheirs")}
            </Button>
          </div>
        </Banner>
      )}
      <Failure message={error} />
      <div className="hstack">
        <Button small kind="solid" type="submit" disabled={busy || theirs !== null || (left !== null && left < 0)}>
          {busy && <Spinner />}
          {common("save")}
        </Button>
        <Button small kind="plain" onClick={onClose}>
          {common("cancel")}
        </Button>
      </div>
    </form>
  );
}

export function WrittenText({ text }: { text: MemoryText }) {
  const t = useTranslations("memory");
  const time = useTimeFormat();
  const [editing, setEditing] = useState(false);
  if (!isWrittenField(text.field)) return null; // 以后加的段：这个版本改不了
  if (editing) {
    return (
      <div className="memory-row">
        <WrittenForm field={text.field} text={text} onClose={() => setEditing(false)} />
      </div>
    );
  }
  return (
    <div className="memory-row written">
      <div className="memory-line">
        <div className="memory-main">
          <span className="b">{text.title}</span>
          {text.text ? (
            <span className="memory-text">
              <LongText text={text.text} />
            </span>
          ) : (
            <span className="sub">{t(`written.empty.${text.field}`)}</span>
          )}
          {text.text && <span className="memory-meta">{[text.origin_label, text.updated_at && t("written.updated", { time: time.moment(text.updated_at) })].filter(Boolean).join(" · ")}</span>}
        </div>
        <Button small kind={text.text ? "plain" : "outline"} onClick={() => setEditing(true)}>
          {t(text.text ? "written.edit" : "written.write")}
        </Button>
      </div>
    </div>
  );
}
