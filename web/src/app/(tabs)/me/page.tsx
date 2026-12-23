"use client";

// 「我的」：概览（后端一次算好：账号、等你处理、找你的和要办的各几件、这个月的花费、终端、记录、调查、管理员的待处理）+ 各页的入口
// （要办的、盯着的、连接器服务端开了才有）。
// 宽屏时设置和管理员也在侧栏左下角的菜单里；手机上没有那个菜单，所以这里也列着。
import { BellRing, BookOpen, Eye, FlaskConical, History, Home, Inbox, KeyRound, MonitorSmartphone, Plug, Settings, Sparkles, User, Users } from "lucide-react";
import Link from "next/link";
import { useTranslations } from "next-intl";

import { getOverview } from "@/api/generated/me/me";
import { MonthSpendingCard } from "@/components/me/MonthSpendingCard";
import { UnavailableNotice } from "@/components/me/UnavailableNotice";
import { TodosEntry } from "@/components/todos/TodosEntry";
import { Avatar, Badge, Button, Failure, Grid2, Group, ListRow, Loading, Page, SecTitle } from "@/components/ui";
import { useApi } from "@/lib/useApi";
import { deviceTimeZone, outreachCounts, overdueErasures, waitingCount } from "@/stores/account";
import { useClientConfig } from "@/stores/clientConfig";

const loadOverview = () => getOverview({ time_zone: deviceTimeZone() });

export default function MePage() {
  const t = useTranslations("me");
  const { data, error, loading } = useApi(loadOverview, { live: true });
  const connectors = useClientConfig((state) => state.config?.features.connectors ?? false);
  const watching = useClientConfig((state) => state.config?.limits.watches_max !== undefined);
  const to = useTranslations("outreach");
  const tw = useTranslations("watches");
  const outreach = outreachCounts(data);
  const unavailable = data?.unavailable ?? []; // 服务端还没升级时没有这一项
  return (
    <Page title={t("title")}>
      {loading && <Loading />}
      <Failure message={error} />
      {data && (
        <>
          <div className="card hstack" style={{ gap: 14 }}>
            <Avatar name={data.account.display_name} large />
            <div className="grow">
              <div className="b text-lg">{data.account.display_name}</div>
              <div className="sub">{t(`roles.${data.account.role}`)}</div>
            </div>
            <Button small kind="plain" href="/me/settings" icon={Settings}>
              {t("menu.settings")}
            </Button>
          </div>
          <UnavailableNotice features={unavailable} />
          <div className="mt-3">
            <Group>
              <ListRow
                href="/pending"
                icon={Inbox}
                title={t("menu.pending")}
                sub={data.pending?.partial ? t("overview.pendingPartial") : t("overview.pending", { count: waitingCount(data) })}
                right={<Badge count={waitingCount(data)} />}
              />
              {data.outreach && (
                <ListRow
                  href="/outreach"
                  icon={BellRing}
                  title={t("menu.outreach")}
                  sub={
                    [outreach.unconfirmed > 0 && to("unconfirmedCount", { count: outreach.unconfirmed }), outreach.unseen > 0 && to("unseenCount", { count: outreach.unseen })].filter(Boolean).join(" · ") ||
                    to("entry")
                  }
                  right={<Badge count={outreach.unseen || outreach.unconfirmed} />}
                />
              )}
              {data.todos && <TodosEntry counts={data.todos} />}
              {watching && <ListRow href="/me/watches" icon={Eye} title={t("menu.watches")} sub={tw("entry")} />}
            </Group>
          </div>
          <div className="mt-3">
            <Grid2>
              <MonthSpendingCard month={data.spending} href="/me/spending" />
              <Link className="card block text-ink no-underline" href="/me/terminals">
                <h2>{t("menu.terminals")}</h2>
                <div>
                  <span className="stat num">{data.terminals.online}</span> <span className="sub">{t("overview.online", { total: data.terminals.total })}</span>
                </div>
                {data.terminals.needs_upgrade > 0 ? (
                  <p className="wrn mt-1.5 text-sm">{t("overview.needsUpgrade", { count: data.terminals.needs_upgrade })}</p>
                ) : (
                  <p className="cap mt-1.5">{t("overview.upToDate")}</p>
                )}
              </Link>
            </Grid2>
          </div>
          <SecTitle>{t("records")}</SecTitle>
          <Group>
            <ListRow href="/chat/backstory" icon={BookOpen} title={t("menu.backstory")} sub={t("overview.backstory", { count: data.memory.background_items })} />
            <ListRow href="/me/memory" icon={Sparkles} title={t("menu.memory")} sub={t("overview.memory", { resident: data.memory.resident, notes: data.memory.notes })} />
            <ListRow href="/me/changes" icon={History} title={t("menu.changes")} sub={t("overview.changes")} />
            <ListRow href="/me/research" icon={FlaskConical} title={t("menu.research")} sub={unavailable.includes("research") ? t("unavailable.row") : t("overview.research", { count: data.research.running })} />
          </Group>
          <SecTitle>{t("aboutHome")}</SecTitle>
          <Group>
            <ListRow href="/me/profile" icon={User} tone="neutral" title={t("menu.profile")} sub={t("overview.profile")} />
            <ListRow href="/me/home" icon={Home} tone="neutral" title={t("menu.home")} sub={t("overview.home")} />
            {connectors && <ListRow href="/me/connectors" icon={Plug} tone="neutral" title={t("menu.connectors")} sub={unavailable.includes("connectors") ? t("unavailable.row") : t("overview.connectors")} />}
          </Group>
          {data.admin && (
            <>
              <SecTitle>{t("menu.admin")}</SecTitle>
              <Group>
                <ListRow
                  href="/me/admin/accounts"
                  icon={Users}
                  tone="neutral"
                  title={t("menu.accounts")}
                  sub={
                    data.admin.overdue_erasures ? (
                      <span className="dng">{t("overview.overdueErasures", { count: data.admin.overdue_erasures })}</span>
                    ) : data.admin.pending_accounts ? (
                      t("overview.pendingAccounts", { count: data.admin.pending_accounts })
                    ) : null
                  }
                  right={<Badge count={overdueErasures(data)} />}
                />
                <ListRow
                  href="/me/admin/terminals"
                  icon={MonitorSmartphone}
                  tone="neutral"
                  title={t("menu.pendingTerminals")}
                  sub={data.admin.pending_terminals ? t("overview.pendingTerminals", { count: data.admin.pending_terminals }) : null}
                />
                <ListRow href="/me/admin/invites" icon={KeyRound} tone="neutral" title={t("menu.invites")} />
              </Group>
            </>
          )}
        </>
      )}
    </Page>
  );
}
