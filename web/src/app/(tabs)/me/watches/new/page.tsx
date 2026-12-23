"use client";

// 盯一件：填好以后服务端当场去看一次，等的时候可以离开、可以取消；看得到的先把现在的值给他看，知道盯对了。没成的回到填好的表单，标出是哪一项。
import { Check } from "lucide-react";
import { useTranslations } from "next-intl";
import { useRouter } from "next/navigation";
import { useEffect, useRef } from "react";

import type { Watch, WatchOptions } from "@/api/generated/model";
import { useHomeToday } from "@/components/todos/useHomeToday";
import { emptyWatch, watchInputOf } from "@/components/watches/draft";
import { formKinds } from "@/components/watches/kinds";
import { Looking } from "@/components/watches/Looking";
import { useWatchList } from "@/components/watches/useWatchList";
import { WatchForm } from "@/components/watches/WatchForm";
import { Button, Failure, Ico, Loading, Page } from "@/components/ui";
import { addDays } from "@/lib/calendarDays";
import { openForm, useWatches } from "@/stores/watches";

function MadeCard({ watch }: { watch: Watch }) {
  const t = useTranslations("watches.made");
  const box = useRef<HTMLDivElement>(null);
  useEffect(() => box.current?.focus(), []);
  return (
    <div className="card stack outline-none" ref={box} tabIndex={-1} role="status">
      <div className="hstack">
        <Ico icon={Check} />
        <span className="b">{t("title")}</span>
      </div>
      <div className="two-lines sub">{watch.what}</div>
      <div>
        <div className="cap">{t(watch.value === null ? "nothing" : "now")}</div>
        <div className="watch-value">{watch.value ?? t(watch.kind === "weather" ? "noForecast" : "waiting")}</div>
      </div>
      <div className="cap">
        <div>{watch.target_label}</div>
        <div>
          {watch.every_label} · {watch.until_label}
        </div>
        <div>{watch.tell_label}</div>
      </div>
      <div className="actions">
        <Button kind="solid" href="/me/watches">
          {t("right")}
        </Button>
        <Button kind="plain" href={`/me/watches/${watch.watch_id}/edit`}>
          {t("wrong")}
        </Button>
        <Button kind="plain" onClick={() => useWatches.setState({ made: null })}>
          {t("another")}
        </Button>
      </div>
    </div>
  );
}

function NewWatch({ options }: { options: WatchOptions }) {
  const router = useRouter();
  const today = useHomeToday();
  const attempt = useWatches((state) => state.attempts.new);
  const made = useWatches((state) => state.made);
  const { create, cancel, forget } = useWatches.getState();
  if (made) return <MadeCard watch={made} />;
  if (attempt?.waiting) return <Looking attempt={attempt} onCancel={() => cancel("new")} />;
  const listed = options.kinds.filter((kind) => formKinds.includes(kind.kind));
  const kind = (listed.find((option) => option.available) ?? listed[0])?.kind ?? "page";
  return (
    <WatchForm
      key={attempt?.startedAt}
      initial={attempt?.draft ?? emptyWatch(kind, today, addDays(today, options.default_days))}
      options={options}
      busy={false}
      problems={attempt?.problems ?? {}}
      message={attempt?.message ?? null}
      onSave={(draft) => void create(draft, watchInputOf(draft, options.kinds.find((option) => option.kind === draft.kind)))}
      onCancel={() => {
        forget("new");
        router.push("/me/watches");
      }}
    />
  );
}

export default function NewWatchPage() {
  const t = useTranslations("watches");
  useWatchList();
  useEffect(() => openForm("new"), []);
  const options = useWatches((state) => state.options);
  const error = useWatches((state) => state.listError);
  return (
    <Page title={t("newTitle")} back="/me/watches">
      {!options && (error ? <Failure message={error} /> : <Loading />)}
      {options && <NewWatch options={options} />}
    </Page>
  );
}
