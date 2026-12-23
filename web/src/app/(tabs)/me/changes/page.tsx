"use client";

// 最近的改动：对话里、手机上、网页里改的都在，新的在前，按天列；能只看删掉的、只看一类（?show=deleted&kind=expense），
// 每一张都能撤销、找回（和对话里的是同一张卡片）。清单和翻页在 stores/changes.ts。
import { History } from "lucide-react";
import { useFormatter, useTranslations } from "next-intl";
import { useRouter, useSearchParams } from "next/navigation";
import { Suspense, useEffect, useMemo } from "react";

import type { Change } from "@/api/generated/model";
import { ChangeCard } from "@/components/changes/ChangeCard";
import { UnavailableNotice } from "@/components/me/UnavailableNotice";
import { Button, Chip, Empty, Failure, Loading, Page, SecTitle, Seg, Spinner } from "@/components/ui";
import { dateOfKey, dayKeyOf, timeOf, todayKey, type DayKey } from "@/lib/calendarDays";
import { changeKinds as kinds, changesOf, useChanges } from "@/stores/changes";


// 挨着的同一天放一组；时间不清楚的（很早以前的）单独一组
function byDay(changes: Change[]): { day: DayKey | null; changes: Change[] }[] {
  const groups: { day: DayKey | null; changes: Change[] }[] = [];
  for (const change of changes) {
    const day = change.at ? dayKeyOf(new Date(change.at)) : null;
    const last = groups.at(-1);
    if (last && last.day === day) last.changes.push(change);
    else groups.push({ day, changes: [change] });
  }
  return groups;
}

function ChangeHistory() {
  const t = useTranslations("changes");
  const format = useFormatter();
  const router = useRouter();
  const query = useSearchParams();
  const deleted = query.get("show") === "deleted";
  const kind = kinds.find((name) => name === query.get("kind")) ?? null;
  const filter = useMemo(() => changesOf(kind, deleted), [kind, deleted]);
  const { list, known, touched } = useChanges();
  const { open, loadOlder } = useChanges.getState();
  useEffect(() => void open(filter), [filter, touched, open]);

  const dayText = (day: DayKey) =>
    format.dateTime(dateOfKey(day), { ...(day.slice(0, 4) === todayKey().slice(0, 4) ? {} : { year: "numeric" }), month: "long", day: "numeric", weekday: "short" });
  const show = (next: { deleted?: boolean; kind?: string | null }) => {
    const wanted = { deleted, kind, ...next };
    const params = new URLSearchParams({ ...(wanted.deleted ? { show: "deleted" } : {}), ...(wanted.kind ? { kind: wanted.kind } : {}) }).toString();
    router.replace(`/me/changes${params && `?${params}`}`);
  };
  const current = list?.filter === filter ? list : null; // 刚换了筛选：旧的不显示
  const shown = (current?.ids ?? []).flatMap((id) => known[id]?.change ?? []);
  return (
    <Page
      title={t("title")}
      back="/me"
      sub={t("hint")}
      actions={
        <Button small kind="plain" href="/chat/deleted">
          {t("deletedConversations")}
        </Button>
      }
    >
      <div className="stack mb-3" style={{ alignItems: "flex-start" }}>
        <Seg<"all" | "deleted">
          value={deleted ? "deleted" : "all"}
          onChange={(value) => show({ deleted: value === "deleted" })}
          options={[
            { value: "all", label: t("all") },
            { value: "deleted", label: t("deleted") },
          ]}
        />
        <div className="wrap">
          <Chip on={!kind} onClick={() => show({ kind: null })}>
            {t("anyKind")}
          </Chip>
          {kinds.map((name) => (
            <Chip key={name} on={kind === name} onClick={() => show({ kind: name })}>
              {t(`kinds.${name}`)}
            </Chip>
          ))}
        </div>
      </div>
      <UnavailableNotice features={current?.unavailable ?? []} />
      <Failure message={current?.error} />
      {!current?.ids ? (
        !current?.error && <Loading />
      ) : shown.length ? (
        byDay(shown).map((group) => (
          <div key={group.changes[0].change_id}>
            <SecTitle>{group.day ? dayText(group.day) : t("noTime")}</SecTitle>
            <div className="change-list">
              {group.changes.map((change) => (
                <ChangeCard key={change.change_id} change={change} time={change.at ? timeOf(change.at) : undefined} />
              ))}
            </div>
          </div>
        ))
      ) : (
        <Empty icon={History}>{t(kind || deleted ? "emptyFiltered" : "empty")}</Empty>
      )}
      {current?.nextBefore != null && (
        <div className="mt-3 text-center">
          <Button small kind="plain" disabled={current.loadingOlder} onClick={() => void loadOlder()}>
            {current.loadingOlder && <Spinner />}
            {t("older")}
          </Button>
        </div>
      )}
    </Page>
  );
}

export default function ChangesPage() {
  return (
    <Suspense>
      <ChangeHistory />
    </Suspense>
  );
}
