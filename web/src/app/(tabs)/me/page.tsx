"use client";

// 「我的」：概览（后端一次算好：账号、这个月的花费、终端、记录、调查、管理员的待处理）+ 各页的入口（连接器服务端开了才有）。
// 宽屏时设置和管理员也在侧栏左下角的菜单里；手机上没有那个菜单，所以这里也列着。
import { BookOpen, FlaskConical, Home, KeyRound, MonitorSmartphone, Plug, Settings, Sparkles, User, Users } from "lucide-react";
import Link from "next/link";
import { useTranslations } from "next-intl";

import { getOverview } from "@/api/generated/me/me";
import type { UnavailableFeature } from "@/api/generated/model";
import { MonthSpendingCard } from "@/components/me/MonthSpendingCard";
import { Avatar, Badge, Banner, Button, Failure, Grid2, Group, ListRow, Loading, Page, SecTitle } from "@/components/ui";
import { useApi } from "@/lib/useApi";
import { deviceTimeZone } from "@/stores/account";
import { useClientConfig } from "@/stores/clientConfig";

const loadOverview = () => getOverview({ time_zone: deviceTimeZone() });

// Unavailable 写明现在用不了的几块（它的库打不开，服务端只关掉了它）；平常没有。以后加的、这个版本不认识的忽略。
function Unavailable({ features }: { features: UnavailableFeature[] }) {
  const t = useTranslations("me.unavailable");
  const names = features.filter((feature) => t.has(`names.${feature}`)).map((feature) => t(`names.${feature}`));
  if (!names.length) return null;
  return (
    <div className="mt-3">
      <Banner>{t("notice", { names: names.join(t("separator")) })}</Banner>
    </div>
  );
}

export default function MePage() {
  const t = useTranslations("me");
  const { data, error, loading } = useApi(loadOverview);
  const connectors = useClientConfig((state) => state.config?.features.connectors ?? false);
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
          <Unavailable features={unavailable} />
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
                <ListRow href="/me/admin/accounts" icon={Users} tone="neutral" title={t("menu.accounts")} right={<Badge count={data.admin.pending_accounts} />} />
                <ListRow href="/me/admin/terminals" icon={MonitorSmartphone} tone="neutral" title={t("menu.pendingTerminals")} right={<Badge count={data.admin.pending_terminals} />} />
                <ListRow href="/me/admin/invites" icon={KeyRound} tone="neutral" title={t("menu.invites")} />
              </Group>
            </>
          )}
        </>
      )}
    </Page>
  );
}
