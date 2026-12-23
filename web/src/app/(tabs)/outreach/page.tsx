"use client";

// 「找你的」：最上面是今天的简报（?briefing=morning 点名要看哪一份）；下面是 haro 提醒过的、催过的、查完了的，新的在前，能只看没看过的（?show=unseen）。
// 没人应的要紧提醒一直放在清单最上面。
// 清单、个数、有没有人应都由服务端给；读到的存在 stores/outreach.ts，和主对话里的卡片是同一份。
import { BellRing } from "lucide-react";
import { useTranslations } from "next-intl";
import { useRouter, useSearchParams } from "next/navigation";
import { Suspense, useCallback, useEffect } from "react";

import { isRead, TodaysBriefings } from "@/components/briefing/TodaysBriefings";
import { OutreachCard } from "@/components/outreach/OutreachCard";
import { Button, Empty, Failure, Loading, Page, SecTitle, Seg, Spinner } from "@/components/ui";
import { useRereading } from "@/lib/rereading";
import { useAccount } from "@/stores/account";
import { useBriefings } from "@/stores/briefings";
import { useChanges } from "@/stores/changes";
import { forgetSeenList, useOutreach, type OutreachView } from "@/stores/outreach";
import { useOutreachSettings } from "@/stores/outreachSettings";

const listId = "outreach-list";

function OlderButton({ view }: { view: OutreachView }) {
  const t = useTranslations("outreach");
  const more = useOutreach((state) => state.lists[view]?.nextBefore != null);
  const loading = useOutreach((state) => state.loadingOlder === view);
  if (!more) return null;
  return (
    <div className="mt-3 text-center">
      <Button small kind="plain" disabled={loading} onClick={() => void useOutreach.getState().loadOlder(view)}>
        {loading && <Spinner />}
        {t(view === "unconfirmed" ? "olderUnconfirmed" : "older")}
      </Button>
    </div>
  );
}

// 今天的简报，已经摆在最上面了的是哪几条：清单里不再列一遍
function useBriefingsAbove(asked: string | null): string[] {
  const listed = useOutreachSettings((state) => state.settings?.briefings) ?? [];
  const today = useBriefings((state) => state.today);
  return listed.filter((setting) => isRead(setting, asked)).flatMap((setting) => today[setting.edition]?.outreach_id ?? []);
}

function OutreachPanel() {
  const t = useTranslations("outreach");
  const router = useRouter();
  const query = useSearchParams();
  const view: OutreachView = query.get("show") === "unseen" ? "unseen" : "all";
  const asked = query.get("briefing");
  const switchTo = (next: "all" | "unseen") => {
    const changed = new URLSearchParams(query);
    if (next === "unseen") changed.set("show", next);
    else changed.delete("show");
    router.replace(changed.size ? `/outreach?${changed}` : "/outreach");
  };
  const list = useOutreach((state) => state.lists[view]);
  const open = useOutreach((state) => state.lists.unconfirmed?.items) ?? [];
  const error = useOutreach((state) => state.errors[view] ?? state.errors.unconfirmed);
  const touched = useChanges((changes) => changes.touched); // 日程删了、改了时间：那一条就算应过了
  const read = useCallback(() => {
    void useOutreach.getState().load("unconfirmed");
    void useOutreach.getState().load(view);
  }, [view]);
  useEffect(read, [read, touched]);
  useEffect(() => forgetSeenList, [view]);
  useRereading(
    useCallback(() => {
      read();
      void useAccount.getState().refresh(); // 侧栏上的数跟着这一页
    }, [read]),
  );
  const briefings = useBriefingsAbove(asked);
  const above = new Set([...open.map((item) => item.outreach.outreach_id), ...briefings]);
  const rest = list?.items.filter((item) => !above.has(item.outreach.outreach_id)) ?? [];
  const onlyBriefings = !!list?.items.length && list.items.every((item) => briefings.includes(item.outreach.outreach_id));
  return (
    <Page title={t("title")} sub={t("hint")}>
      <TodaysBriefings asked={asked} failure={error} />
      <Seg<"all" | "unseen">
        value={view === "unseen" ? "unseen" : "all"}
        onChange={switchTo}
        options={[
          { value: "all", label: t("all") },
          { value: "unseen", label: t("unseen") },
        ]}
      />
      {error && (
        <div className="mt-3">
          <Failure message={error} />
        </div>
      )}
      <div id={listId} tabIndex={-1} className="outline-none">
        {open.length > 0 && (
          <>
            <SecTitle>{t("unconfirmed")}</SecTitle>
            <div className="outreach-list">
              {open.map((item) => (
                <OutreachCard key={item.outreach.outreach_id} outreach={item.outreach} text={item.text} seq={item.seq} listed leaveTo={listId} />
              ))}
            </div>
            <OlderButton view="unconfirmed" />
          </>
        )}
        {!list && !error && (
          <div className="mt-3">
            <Loading />
          </div>
        )}
        {list && (
          <>
            {open.length > 0 && rest.length > 0 && <SecTitle>{t("others")}</SecTitle>}
            {rest.length > 0 && (
              <div className={open.length ? "outreach-list" : "outreach-list mt-3"}>
                {rest.map((item) => (
                  <OutreachCard key={item.outreach.outreach_id} outreach={item.outreach} text={item.text} seq={item.seq} listed />
                ))}
              </div>
            )}
            {!rest.length && !onlyBriefings && (view === "unseen" || !open.length) && (
              <div className="mt-3">
                <Empty icon={BellRing}>{t(view === "unseen" ? "emptyUnseen" : "empty")}</Empty>
              </div>
            )}
            <OlderButton view={view} />
          </>
        )}
      </div>
    </Page>
  );
}

export default function OutreachPageRoute() {
  return (
    <Suspense>
      <OutreachPanel />
    </Suspense>
  );
}
