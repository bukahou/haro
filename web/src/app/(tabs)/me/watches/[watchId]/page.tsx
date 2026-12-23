"use client";

// 盯着的一件：现在的值、从什么变成什么、多久看一次、到哪天、停了的为什么、怎么弄好；改、停、重开、删；下面是每次看到了什么（?show=changed 只看有变化的）。
import { ExternalLink, Pause, Pencil, Play, Trash2 } from "lucide-react";
import { useTranslations } from "next-intl";
import { useParams, useRouter, useSearchParams } from "next/navigation";
import { Suspense, useCallback, useEffect } from "react";

import type { Watch } from "@/api/generated/model";
import { LongText } from "@/components/changes/parts";
import { useUndoToast } from "@/components/changes/useUndoToast";
import { confirmDialog, showToast } from "@/components/overlay";
import { CheckRow } from "@/components/watches/CheckRow";
import { FixNotice } from "@/components/watches/FixNotice";
import { changeOf, iconOfKind } from "@/components/watches/kinds";
import { StateTag } from "@/components/watches/WatchRow";
import { Banner, Button, Empty, Failure, Group, Ico, KV, KVRow, Loading, Page, SecTitle, Seg, Spinner } from "@/components/ui";
import { useTimeFormat } from "@/lib/format";
import { useRereading } from "@/lib/rereading";
import { webLink } from "@/lib/webLink";
import { useChanges } from "@/stores/changes";
import { checksKey, useWatches } from "@/stores/watches";

function AttemptNotice({ watchId }: { watchId: number }) {
  const t = useTranslations("watches.attempt");
  const attempt = useWatches((state) => state.attempts[watchId]);
  if (!attempt) return null;
  return (
    <div className="mb-3">
      <Banner tone={attempt.waiting ? "accent" : "warn"}>
        {t(attempt.waiting ? "changing" : "notChanged")}
        <div className="card-acts mt-2">
          <Button small href={`/me/watches/${watchId}/edit`}>
            {t(attempt.waiting ? "show" : "resume")}
          </Button>
          {!attempt.waiting && (
            <Button small kind="plain" onClick={() => useWatches.getState().forget(watchId)}>
              {t("dropChange")}
            </Button>
          )}
        </div>
      </Banner>
    </div>
  );
}

function WatchCard({ watch }: { watch: Watch }) {
  const t = useTranslations("watches");
  const common = useTranslations("common");
  const time = useTimeFormat();
  const router = useRouter();
  const showWithUndo = useUndoToast();
  const acting = useWatches((state) => state.acting[watch.watch_id] ?? false);
  const page = webLink(watch.url);
  const change = changeOf(watch.kind, watch.change_label);
  const setPaused = async (paused: boolean) => {
    const trouble = await useWatches.getState().setPaused(watch.watch_id, paused);
    showToast(trouble ?? t(paused ? "paused" : "resumed"));
  };
  const remove = async () => {
    await useWatches.getState().remove(watch.watch_id);
    showWithUndo(t("deleted"), { kind: ["watch"], action: ["deleted"] }, String(watch.watch_id), () => router.push(`/me/watches/${watch.watch_id}`));
    router.replace("/me/watches");
  };
  return (
    <div className="card stack watch-card">
      <div className="hstack" style={{ alignItems: "flex-start", gap: 12 }}>
        <Ico icon={iconOfKind(watch.kind)} tone={watch.can_pause ? "accent" : "neutral"} />
        <div className="grow b">
          <LongText text={watch.what} />
        </div>
        <StateTag watch={watch} />
      </div>
      {watch.state_note && (watch.state === "done" ? <Banner tone="accent">{watch.state_note}</Banner> : <FixNotice note={watch.state_note} screen={watch.fix_screen} />)}
      <div>
        <div className="cap">{watch.value_at ? t("seenAt", { time: time.moment(watch.value_at) }) : t("now")}</div>
        <div className="watch-value">{watch.value ? <LongText text={watch.value} /> : <span className="mut">{t("noValue")}</span>}</div>
        {change && (
          <div className="sub">
            <LongText text={change} />
            {watch.changed_at && <span className="cap num"> {time.moment(watch.changed_at)}</span>}
          </div>
        )}
      </div>
      {watch.last_problem && !watch.state_note && <FixNotice note={t("lastProblem", { why: watch.last_problem })} screen={watch.fix_screen} />}
      <KV>
        <KVRow label={t("fields.target")}>
          {watch.target_label}
          {page && (
            <div>
              <a className="sec-link check-link" href={page.href} target="_blank" rel="noopener noreferrer">
                <ExternalLink size={14} aria-hidden />
                {t("check.openPage")}
              </a>
            </div>
          )}
        </KVRow>
        <KVRow label={t("fields.every")}>
          {watch.every_label} · {watch.until_label}
        </KVRow>
        <KVRow label={t("fields.tell")}>{watch.tell_label}</KVRow>
        {watch.next_check_at && <KVRow label={t("fields.next")}>{time.moment(watch.next_check_at)}</KVRow>}
      </KV>
      <div className="actions" style={{ marginTop: 4 }}>
        {watch.can_resume && (
          <Button kind="solid" icon={acting ? undefined : Play} disabled={acting} onClick={() => void setPaused(false)}>
            {acting && <Spinner />}
            {t("resume")}
          </Button>
        )}
        <Button icon={Pencil} href={`/me/watches/${watch.watch_id}/edit`}>
          {common("edit")}
        </Button>
        {watch.can_pause && (
          <Button icon={acting ? undefined : Pause} disabled={acting} onClick={() => void setPaused(true)}>
            {acting && <Spinner />}
            {t("pause")}
          </Button>
        )}
        <Button
          kind="danger"
          icon={Trash2}
          onClick={() =>
            confirmDialog({
              title: t("deleteTitle"),
              body: <span className="break-anywhere">{t("deleteBody", { what: watch.what })}</span>,
              confirm: common("delete"),
              cancel: common("cancel"),
              run: remove,
            })
          }
        >
          {common("delete")}
        </Button>
      </div>
    </div>
  );
}

function Checks({ watch }: { watch: Watch }) {
  const t = useTranslations("watches.checks");
  const router = useRouter();
  const changedOnly = useSearchParams().get("show") === "changed";
  const key = checksKey(watch.watch_id, changedOnly);
  const list = useWatches((state) => state.checks[key]);
  const error = useWatches((state) => state.checkErrors[key]);
  const loadingOlder = useWatches((state) => state.loadingOlder === key);
  // 又看了一次、改了盯什么：记录跟着重新读
  const seen = `${watch.value_at} ${watch.next_check_at} ${watch.updated_at}`;
  useEffect(() => void useWatches.getState().loadChecks(watch.watch_id, changedOnly), [watch.watch_id, changedOnly, seen]);
  return (
    <>
      <div className="between check-head">
        <SecTitle>{t("title")}</SecTitle>
        <Seg<"all" | "changed">
          value={changedOnly ? "changed" : "all"}
          onChange={(value) => router.replace(`/me/watches/${watch.watch_id}${value === "changed" ? "?show=changed" : ""}`, { scroll: false })}
          options={[
            { value: "all", label: t("all") },
            { value: "changed", label: t("changed") },
          ]}
        />
      </div>
      {error && <Failure message={error} />}
      {!list && !error && <Loading />}
      {list && !list.checks.length && <Empty>{t(changedOnly ? "emptyChanged" : "empty")}</Empty>}
      {!!list?.checks.length && (
        <Group>
          {list.checks.map((check) => (
            <CheckRow key={check.check_id} check={check} kind={watch.kind} />
          ))}
        </Group>
      )}
      {list?.nextBefore != null && (
        <div className="mt-3 text-center">
          <Button small kind="plain" disabled={loadingOlder} onClick={() => void useWatches.getState().loadOlderChecks(watch.watch_id, changedOnly)}>
            {loadingOlder && <Spinner />}
            {t("older")}
          </Button>
        </div>
      )}
      <p className="cap mt-3">{t("kept")}</p>
    </>
  );
}

function WatchDetail() {
  const t = useTranslations("watches");
  const watchId = Number(useParams<{ watchId: string }>().watchId);
  const watch = useWatches((state) => state.known[watchId]?.watch);
  const missing = useWatches((state) => state.missing[watchId]);
  const touched = useChanges((changes) => changes.touched);
  const read = useCallback(() => void useWatches.getState().read(watchId), [watchId]);
  useEffect(read, [read, touched]);
  useRereading(read);
  return (
    <Page title={t("one")} back="/me/watches">
      {!watch && !missing && <Loading />}
      {missing && (
        <div className="mb-3">
          <Failure message={missing.gone ? t("gone") : missing.message} />
        </div>
      )}
      {watch && (
        <>
          <AttemptNotice watchId={watchId} />
          <WatchCard watch={watch} />
          <Checks watch={watch} />
        </>
      )}
    </Page>
  );
}

export default function WatchPage() {
  return (
    <Suspense>
      <WatchDetail />
    </Suspense>
  );
}
