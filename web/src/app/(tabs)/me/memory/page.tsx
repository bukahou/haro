"use client";

// 长期记忆：haro 记下的事。可以改内容、改什么时候带着（永远 / 每次 / 用到再找），可以忘掉、找回；忘掉的单独一节；能往前翻、能搜。
import { Info, Search } from "lucide-react";
import { useTranslations } from "next-intl";
import { useCallback, useEffect, useState } from "react";

import { forgetNote, listNotes, restoreNote, searchNotes, updateNote } from "@/api/generated/memory/memory";
import type { Note, NoteList as NotePage } from "@/api/generated/model";
import { fieldProblemsOf, problemMessage, type FieldProblems } from "@/api/problem";
import { afterReload, carries, carryOf, noteUpdateOf, withOlder, type NoteDraft } from "@/components/me/notes";
import { showToast } from "@/components/overlay";
import { SearchField } from "@/components/SearchField";
import { Banner, Bar, Button, Empty, Failure, Field, Group, Loading, Page, SecTitle, Seg, Tag } from "@/components/ui";
import { useTimeFormat } from "@/lib/format";
import { useApi } from "@/lib/useApi";
import { useChanges } from "@/stores/changes";
import { useClientConfig } from "@/stores/clientConfig";

// 改一条：内容、什么时候带着。放不下（409）、哪一项不对，都显示服务端写的说明，框不关
function NoteForm({ note, onSaved, onCancel }: { note: Note; onSaved: (saved: Note) => void; onCancel: () => void }) {
  const t = useTranslations();
  const maxChars = useClientConfig((state) => state.config?.limits.note_max_chars);
  const [draft, setDraft] = useState<NoteDraft>({ content: note.content, carry: carryOf(note) });
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [problems, setProblems] = useState<FieldProblems>({});
  const save = async () => {
    const update = noteUpdateOf(note, draft);
    if (!update) return onCancel();
    setBusy(true);
    setError(null);
    setProblems({});
    try {
      onSaved(await updateNote(note.note_id, update));
    } catch (failure) {
      const fields = fieldProblemsOf(failure);
      setProblems(fields);
      if (!fields["/content"]) setError(problemMessage(failure));
      setBusy(false);
    }
  };
  return (
    <form
      className="grow stack"
      onSubmit={(event) => {
        event.preventDefault();
        void save();
      }}
    >
      <Field
        label={t("memory.content")}
        error={problems["/content"]}
        note={maxChars ? t("memory.chars", { count: [...draft.content].length, max: maxChars }) : undefined}
      >
        <textarea className="input" style={{ minHeight: 84 }} autoFocus value={draft.content} maxLength={maxChars} onChange={(event) => setDraft({ ...draft, content: event.target.value })} />
      </Field>
      <div className="field">
        <span>{t("memory.carryLabel")}</span>
        <div>
          <Seg value={draft.carry} onChange={(carry) => setDraft({ ...draft, carry })} options={carries.map((carry) => ({ value: carry, label: t(`memory.carry.${carry}`) }))} />
        </div>
        <span className="cap">{t(`memory.carryHint.${draft.carry}`)}</span>
      </div>
      <Failure message={error} />
      <div className="hstack">
        <Button small kind="solid" type="submit" disabled={busy || !draft.content.trim()}>
          {t("common.save")}
        </Button>
        <Button small kind="plain" onClick={onCancel}>
          {t("common.cancel")}
        </Button>
      </div>
    </form>
  );
}

// leftOut：标着每次带着、位置不够没带上。onChanged：改了一条之后，saved 是改后的（忘掉、找回时是 null）
function NoteRow({ note, leftOut, onChanged }: { note: Note; leftOut?: boolean; onChanged: (saved: Note | null) => void }) {
  const t = useTranslations("memory");
  const common = useTranslations("common");
  const time = useTimeFormat();
  const [busy, setBusy] = useState(false);
  const [editing, setEditing] = useState(false);
  const [notice, setNotice] = useState<string | null>(null);
  const forgotten = note.forgotten_at !== null;
  const act = async () => {
    setBusy(true);
    try {
      if (forgotten) {
        await restoreNote(note.note_id);
        showToast(t("restored"));
      } else {
        await forgetNote(note.note_id);
        showToast(t("forgotten"));
      }
      onChanged(null);
    } catch (failure) {
      showToast(problemMessage(failure));
    } finally {
      setBusy(false);
    }
  };
  if (editing) {
    return (
      <div className="row" style={{ cursor: "default" }}>
        <NoteForm
          note={note}
          onCancel={() => setEditing(false)}
          onSaved={(saved) => {
            setEditing(false);
            setNotice(saved.notice ?? null);
            showToast(common("saved"));
            onChanged(saved);
          }}
        />
      </div>
    );
  }
  return (
    <div className="row" style={{ alignItems: "flex-start", cursor: "default" }}>
      <div className="grow">
        <div className={forgotten ? "text-muted line-through" : undefined} style={{ overflowWrap: "anywhere" }}>
          {note.content}
        </div>
        <div className="wrap mt-1.5 items-center">
          {note.resident && <Tag tone="accent">{t(`carry.${carryOf(note)}`)}</Tag>}
          {leftOut && <Tag tone="warn">{t("leftOut")}</Tag>}
          <span className="cap">{note.updated_at && note.updated_at !== note.created_at ? t("changedAt", { time: time.dateTime(note.updated_at) }) : time.dateTime(note.created_at)}</span>
        </div>
        {notice && (
          <div className="mt-2">
            <Banner>{notice}</Banner>
          </div>
        )}
      </div>
      <div className="wrap" style={{ gap: 4, justifyContent: "flex-end" }}>
        {!forgotten && (
          <Button small kind="plain" onClick={() => setEditing(true)}>
            {common("edit")}
          </Button>
        )}
        <Button small kind={forgotten ? "outline" : "plain"} disabled={busy} onClick={() => void act()}>
          {forgotten ? t("restore") : t("forget")}
        </Button>
      </div>
    </div>
  );
}

// 每次说话都带着的那几条占了多少位置；放不下的时候服务端给一句说明
function ResidentUsage({ usage }: { usage: NotePage["resident_usage"] }) {
  const t = useTranslations("memory");
  return (
    <div className="card mb-3">
      <div className="between mb-2">
        <span className="sub">{t("usageTitle")}</span>
        <span className="cap num">{t("chars", { count: usage.used_chars, max: usage.max_chars })}</span>
      </div>
      <Bar ratio={usage.max_chars ? usage.used_chars / usage.max_chars : 0} warn={!!usage.note} />
      {usage.note && (
        <div className="mt-2.5">
          <Banner icon={Info}>{usage.note}</Banner>
        </div>
      )}
    </div>
  );
}

// 记的事一页一页往前翻；改了、忘掉了以后重新读第一页，翻出来的留着。忘掉的那一节每页都一样（第一页的为准）。
function NoteList() {
  const t = useTranslations("memory");
  const [list, setList] = useState<NotePage | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loadingOlder, setLoadingOlder] = useState(false);
  const touched = useChanges((changes) => changes.touched); // 开着的时候在别处改了（还在答的对话里记下的、撤销的）
  const reload = useCallback((fromStart = false) => {
    listNotes().then(
      (first) => {
        setList((held) => afterReload(fromStart ? null : held, first));
        setError(null);
      },
      (failure: unknown) => setError(problemMessage(failure)),
    );
  }, []);
  useEffect(() => reload(), [reload, touched]);
  const loadOlder = async () => {
    if (!list || list.next_before === null) return;
    setLoadingOlder(true);
    try {
      const page = await listNotes({ before: list.next_before });
      setList((held) => held && withOlder(held, page));
    } catch (failure) {
      setError(problemMessage(failure));
    } finally {
      setLoadingOlder(false);
    }
  };
  if (!list) return error ? <Failure message={error} /> : <Loading />;
  const leftOut = new Set(list.resident_usage?.left_out ?? []);
  const changed = (note: Note) => (saved: Note | null) => {
    if (saved) setList((held) => held && { ...held, notes: held.notes.map((other) => (other.note_id === saved.note_id ? saved : other)) });
    reload(note.forgotten_at !== null); // 找回来的可能在往前翻的那几页里：从第一页重来
  };
  return (
    <>
      <Failure message={error} />
      {list.resident_usage && <ResidentUsage usage={list.resident_usage} />}
      <p className="sub mb-2.5">{t("count", { count: list.total })}</p>
      {list.notes.length ? (
        <Group>
          {list.notes.map((note) => (
            <NoteRow key={note.note_id} note={note} leftOut={leftOut.has(note.note_id)} onChanged={changed(note)} />
          ))}
        </Group>
      ) : (
        <Empty>{t("empty")}</Empty>
      )}
      {list.next_before !== null && (
        <div className="mt-3 text-center">
          <Button small kind="plain" disabled={loadingOlder} onClick={() => void loadOlder()}>
            {t("older")}
          </Button>
        </div>
      )}
      {list.forgotten.length > 0 && (
        <>
          <SecTitle>{t("forgottenSection")}</SecTitle>
          <Group>
            {list.forgotten.map((note) => (
              <NoteRow key={note.note_id} note={note} onChanged={changed(note)} />
            ))}
          </Group>
        </>
      )}
    </>
  );
}

// 搜记的事（后端按文字和按意思找，合在一起、新的在前；忘掉的不算）。
function SearchResults({ q }: { q: string }) {
  const t = useTranslations("memory");
  const { data, error, loading, reload } = useApi(useCallback(() => searchNotes({ q }), [q]), { live: true });
  if (loading && !data) return <Loading />;
  if (error) return <Failure message={error} />;
  if (!data?.length) return <Empty icon={Search}>{t("searchNone", { q })}</Empty>;
  return (
    <Group>
      {data.map((note) => (
        <NoteRow key={note.note_id} note={note} onChanged={() => void reload()} />
      ))}
    </Group>
  );
}

export default function MemoryPage() {
  const t = useTranslations("memory");
  const [q, setQ] = useState("");
  return (
    <Page title={t("title")} back="/me" sub={t("hint")}>
      <SearchField placeholder={t("searchPlaceholder")} onSearch={setQ} />
      {q ? <SearchResults key={q} q={q} /> : <NoteList />}
    </Page>
  );
}
