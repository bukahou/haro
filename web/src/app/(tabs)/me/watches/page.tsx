"use client";

// 盯着的：还在盯的在前，停了的在后；最上面是正在当场看的那一件、没盯成的那一件（填的东西还在）。先后、写的字都是服务端给的。
import { Eye, Plus } from "lucide-react";
import { useTranslations } from "next-intl";

import type { Watch } from "@/api/generated/model";
import { useLookingText } from "@/components/watches/Looking";
import { useWatchList } from "@/components/watches/useWatchList";
import { WatchRow } from "@/components/watches/WatchRow";
import { Banner, Button, Empty, Failure, Group, ListRow, Loading, Page, SecTitle, Spinner } from "@/components/ui";
import { useClientConfig } from "@/stores/clientConfig";
import { useWatches } from "@/stores/watches";

function AttemptNotice() {
  const t = useTranslations("watches.attempt");
  const attempt = useWatches((state) => state.attempts.new);
  const looking = useLookingText();
  if (!attempt) return null;
  if (attempt.waiting) {
    return (
      <Group className="mb-3">
        <ListRow href="/me/watches/new" title={<span className="hstack"><Spinner />{looking(attempt.draft)}</span>} sub={<span className="two-lines">{attempt.draft.what}</span>} />
      </Group>
    );
  }
  return (
    <div className="mb-3">
      <Banner>
        <span className="two-lines">{t("notMade", { what: attempt.draft.what })}</span>
        <div className="card-acts mt-2">
          <Button small href="/me/watches/new">
            {t("resume")}
          </Button>
          <Button small kind="plain" onClick={() => useWatches.getState().forget("new")}>
            {t("drop")}
          </Button>
        </div>
      </Banner>
    </div>
  );
}

export default function WatchesPage() {
  const t = useTranslations("watches");
  useWatchList();
  const order = useWatches((state) => state.order);
  const known = useWatches((state) => state.known);
  const error = useWatches((state) => state.listError);
  const max = useClientConfig((state) => state.config?.limits.watches_max);
  const watches = (order ?? []).flatMap((id) => known[id]?.watch ?? []);
  const active = watches.filter((watch) => watch.can_pause);
  const stopped = watches.filter((watch) => !watch.can_pause);
  const rows = (list: Watch[]) => (
    <Group>
      {list.map((watch) => (
        <WatchRow key={watch.watch_id} watch={watch} />
      ))}
    </Group>
  );
  return (
    <Page
      title={t("title")}
      back="/me"
      sub={t("hint")}
      actions={
        <Button small kind="solid" href="/me/watches/new" icon={Plus}>
          {t("new")}
        </Button>
      }
    >
      <AttemptNotice />
      {error && (
        <div className="mb-3">
          <Failure message={error} />
        </div>
      )}
      {!order && !error && <Loading />}
      {order && !watches.length && <Empty icon={Eye}>{t("empty")}</Empty>}
      {active.length > 0 && (
        <>
          <SecTitle>{max === undefined ? t("active") : t("activeCount", { count: active.length, max })}</SecTitle>
          {rows(active)}
        </>
      )}
      {stopped.length > 0 && (
        <>
          <SecTitle>{t("stopped")}</SecTitle>
          {rows(stopped)}
        </>
      )}
    </Page>
  );
}
