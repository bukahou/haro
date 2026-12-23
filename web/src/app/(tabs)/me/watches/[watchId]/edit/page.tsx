"use client";

// 改盯着的一件：只交改了的几项。换了盯什么的，服务端当场再看一次，看不了的整个不改；等的时候可以离开、可以取消。
import { useTranslations } from "next-intl";
import { useParams, useRouter } from "next/navigation";
import { useEffect, useRef, useState } from "react";

import type { Watch, WatchOptions } from "@/api/generated/model";
import { showToast } from "@/components/overlay";
import { useHomeToday } from "@/components/todos/useHomeToday";
import { draftOfWatch, watchPatchOf } from "@/components/watches/draft";
import { Looking } from "@/components/watches/Looking";
import { useWatchList } from "@/components/watches/useWatchList";
import { WatchForm } from "@/components/watches/WatchForm";
import { Failure, Loading, Page } from "@/components/ui";
import { openForm, useWatches } from "@/stores/watches";

function WatchEditor({ watch, options }: { watch: Watch; options: WatchOptions }) {
  const common = useTranslations("common");
  const router = useRouter();
  const today = useHomeToday();
  const [original] = useState(() => draftOfWatch(watch, today)); // 打开时的样子：只交和它不一样的几项
  const attempt = useWatches((state) => state.attempts[watch.watch_id]);
  const { change, cancel, forget } = useWatches.getState();
  const detail = `/me/watches/${watch.watch_id}`;
  const waited = useRef(false);
  useEffect(() => {
    if (attempt?.waiting) waited.current = true;
    else if (waited.current && !attempt) { // 改好了；没成的留着
      showToast(common("saved"));
      router.replace(detail);
    } else waited.current = false;
  }, [attempt, router, detail, common]);
  if (attempt?.waiting && attempt.looking) return <Looking attempt={attempt} onCancel={() => cancel(watch.watch_id)} />;
  return (
    <WatchForm
      key={attempt?.startedAt}
      initial={attempt?.draft ?? original}
      options={options}
      watch={watch}
      busy={attempt?.waiting ?? false}
      problems={attempt?.problems ?? {}}
      message={attempt?.message ?? null}
      onSave={(draft) => {
        const patch = watchPatchOf(original, draft);
        if (patch) void change(watch.watch_id, draft, patch);
        else router.push(detail);
      }}
      onCancel={() => {
        forget(watch.watch_id);
        router.push(detail);
      }}
    />
  );
}

export default function EditWatchPage() {
  const t = useTranslations("watches");
  const watchId = Number(useParams<{ watchId: string }>().watchId);
  useWatchList();
  useEffect(() => openForm(watchId), [watchId]);
  useEffect(() => void useWatches.getState().read(watchId), [watchId]);
  const watch = useWatches((state) => state.known[watchId]?.watch);
  const missing = useWatches((state) => state.missing[watchId]);
  const options = useWatches((state) => state.options);
  const error = useWatches((state) => state.listError);
  return (
    <Page title={t("editTitle")} back={`/me/watches/${watchId}`}>
      {(!watch || !options) && (missing || error ? <Failure message={missing?.gone ? t("gone") : (missing?.message ?? error)} /> : <Loading />)}
      {watch && options && <WatchEditor watch={watch} options={options} />}
    </Page>
  );
}
