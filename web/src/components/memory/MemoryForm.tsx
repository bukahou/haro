"use client";

// 改一条：内容、放在哪一组、什么时候带着。记着的一条、搬过来的草稿里的一条是同一个框；只交改了的几项。
import { useTranslations } from "next-intl";
import { useState } from "react";

import { Button, Failure, Field, Seg, Spinner } from "@/components/ui";
import type { FieldProblems } from "@/api/problem";
import { charsLeft } from "@/lib/charsLeft";
import { useClientConfig } from "@/stores/clientConfig";

import { carries, patchOf, type Carry, type Editable, type ItemPatch } from "./edits";

export interface GroupName {
  key: string;
  title: string;
}

interface MemoryFormProps {
  item: Editable;
  groups: GroupName[]; // 能放的几组（名字、先后是服务端给的）
  // 交上去；做成了返回 null（框由外面关），没做成返回说明
  onSave: (patch: ItemPatch) => Promise<{ message: string; problems: FieldProblems } | null>;
  onCancel: () => void;
}

export function MemoryForm({ item, groups, onSave, onCancel }: MemoryFormProps) {
  const t = useTranslations("memory");
  const common = useTranslations("common");
  const maxChars = useClientConfig((state) => state.config?.limits.note_max_chars);
  const [draft, setDraft] = useState<Editable>({ text: item.text, group: item.group, carry: item.carry });
  const [busy, setBusy] = useState(false);
  const [trouble, setTrouble] = useState<{ message: string; problems: FieldProblems } | null>(null);
  const left = charsLeft(draft.text, maxChars);
  const save = async () => {
    const patch = patchOf(item, draft);
    if (!patch) return onCancel();
    setBusy(true);
    setTrouble(null);
    const failed = await onSave(patch);
    if (failed) {
      setTrouble(failed);
      setBusy(false);
    }
  };
  const problems = trouble?.problems ?? {};
  return (
    <form
      className="memory-form"
      onSubmit={(event) => {
        event.preventDefault();
        void save();
      }}
    >
      <Field label={t("content")} error={problems["/text"]} note={left !== null && (left < 0 ? t("charsOver", { count: -left }) : t("charsLeft", { count: left }))}>
        <textarea className="input" style={{ minHeight: 84 }} autoFocus value={draft.text} onChange={(event) => setDraft({ ...draft, text: event.target.value })} />
      </Field>
      <Field label={t("group")} error={problems["/group"]}>
        <select className="input" value={draft.group} onChange={(event) => setDraft({ ...draft, group: event.target.value })}>
          {groups.map((group) => (
            <option key={group.key} value={group.key}>
              {group.title}
            </option>
          ))}
        </select>
      </Field>
      {(carries as readonly string[]).includes(item.carry) && (
        <div className="field">
          <span>{t("carryLabel")}</span>
          <div>
            <Seg value={draft.carry as Carry} onChange={(carry) => setDraft({ ...draft, carry })} options={carries.map((carry) => ({ value: carry, label: t(`carry.${carry}`) }))} />
          </div>
          <span className="cap">{t(`carryHint.${draft.carry as Carry}`)}</span>
        </div>
      )}
      {trouble && !problems["/text"] && !problems["/group"] && <Failure message={trouble.message} />}
      <div className="hstack">
        <Button small kind="solid" type="submit" disabled={busy || !draft.text.trim() || (left !== null && left < 0)}>
          {busy && <Spinner />}
          {common("save")}
        </Button>
        <Button small kind="plain" onClick={onCancel}>
          {common("cancel")}
        </Button>
      </div>
    </form>
  );
}
