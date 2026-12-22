"use client";

// 长期记忆：haro 记下的事（常驻的每轮都带上，别的需要时按意思找）。可以忘掉、找回；忘掉的单独一节；能往前翻、能搜。
import { Search } from "lucide-react";
import { useTranslations } from "next-intl";
import { useCallback, useEffect, useState } from "react";

import { forgetNote, listNotes, restoreNote, searchNotes } from "@/api/generated/memory/memory";
import type { Note } from "@/api/generated/model";
import { problemMessage } from "@/api/problem";
import { showToast } from "@/components/overlay";
import { SearchField } from "@/components/SearchField";
import { Button, Empty, Failure, Group, Loading, Page, SecTitle, Tag } from "@/components/ui";
import { useTimeFormat } from "@/lib/format";
import { useApi } from "@/lib/useApi";

function NoteRow({ note, reload }: { note: Note; reload: () => void }) {
  const t = useTranslations("memory");
  const time = useTimeFormat();
  const [busy, setBusy] = useState(false);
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
      reload();
    } catch (failure) {
      showToast(problemMessage(failure));
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="row" style={{ alignItems: "flex-start", cursor: "default" }}>
      <div className="grow">
        <div className={forgotten ? "text-muted line-through" : undefined}>{note.content}</div>
        <div className="wrap mt-1.5 items-center">
          {note.resident && <Tag tone="accent">{t("resident")}</Tag>}
          <span className="cap">{time.dateTime(note.created_at)}</span>
        </div>
      </div>
      <Button small kind={forgotten ? "outline" : "plain"} disabled={busy} onClick={() => void act()}>
        {forgotten ? t("restore") : t("forget")}
      </Button>
    </div>
  );
}

// 记的事一页一页往前翻：忘掉的那一节每页都一样（第一页的为准）；忘掉、找回之后从第一页重读。
function NoteList() {
  const t = useTranslations("memory");
  const [list, setList] = useState<{ notes: Note[]; forgotten: Note[]; total: number; nextBefore: number | null } | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loadingOlder, setLoadingOlder] = useState(false);
  const reload = useCallback(() => {
    listNotes().then(
      (page) => {
        setList({ notes: page.notes, forgotten: page.forgotten, total: page.total, nextBefore: page.next_before });
        setError(null);
      },
      (failure: unknown) => setError(problemMessage(failure)),
    );
  }, []);
  useEffect(reload, [reload]);
  const loadOlder = async () => {
    if (!list || list.nextBefore === null) return;
    setLoadingOlder(true);
    try {
      const page = await listNotes({ before: list.nextBefore });
      setList((current) => current && { ...current, notes: [...current.notes, ...page.notes], nextBefore: page.next_before });
    } catch (failure) {
      setError(problemMessage(failure));
    } finally {
      setLoadingOlder(false);
    }
  };
  if (!list) return error ? <Failure message={error} /> : <Loading />;
  return (
    <>
      <Failure message={error} />
      <p className="sub mb-2.5">{t("count", { count: list.total })}</p>
      {list.notes.length ? (
        <Group>
          {list.notes.map((note) => (
            <NoteRow key={note.note_id} note={note} reload={reload} />
          ))}
        </Group>
      ) : (
        <Empty>{t("empty")}</Empty>
      )}
      {list.nextBefore !== null && (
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
              <NoteRow key={note.note_id} note={note} reload={reload} />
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
  const { data, error, loading, reload } = useApi(useCallback(() => searchNotes({ q }), [q]));
  if (loading && !data) return <Loading />;
  if (error) return <Failure message={error} />;
  if (!data?.length) return <Empty icon={Search}>{t("searchNone", { q })}</Empty>;
  return (
    <Group>
      {data.map((note) => (
        <NoteRow key={note.note_id} note={note} reload={reload} />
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
