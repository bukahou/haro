"use client";

// 管理员：集群里的服务说的事。还没恢复的在上面，恢复了的在下面，各自能往前翻；只写最近一次收到是什么时候，⛔ 一件都没有时不写「一切正常」。
import { BellRing } from "lucide-react";
import { useTranslations } from "next-intl";
import { useCallback, useState } from "react";

import { listServiceAlerts } from "@/api/generated/admin/admin";
import type { ServiceAlert } from "@/api/generated/model";
import { problemMessage } from "@/api/problem";
import { severityTone } from "@/components/services/alertTone";
import { Button, Empty, Failure, Group, ListRow, Loading, Page, SecTitle, Spinner, Tag } from "@/components/ui";
import { useRereading } from "@/lib/rereading";
import { useApi } from "@/lib/useApi";

function AlertRow({ alert }: { alert: ServiceAlert }) {
  return (
    <ListRow
      top
      href={`/me/admin/service-alerts/${alert.alert_id}`}
      title={
        <>
          <span className="break-words">{alert.title}</span> <Tag tone={severityTone(alert)}>{alert.severity_label}</Tag>
        </>
      }
      sub={`${alert.service_name} · ${alert.state_label} · ${alert.last_received_label}`}
    />
  );
}

// 一种（还没恢复 / 恢复了）的清单；往前翻的接在后面，重新读时从头
function AlertList({ state }: { state: "open" | "recovered" }) {
  const t = useTranslations("admin.serviceAlerts");
  const first = useApi(useCallback(() => listServiceAlerts({ state }), [state]));
  const [older, setOlder] = useState<{ items: ServiceAlert[]; next: string | null; after: string | null }>({ items: [], next: null, after: null });
  const [busy, setBusy] = useState(false);
  const [trouble, setTrouble] = useState<string | null>(null);
  const { reload, data } = first;
  useRereading(reload);
  const turned = older.after !== null && older.after === data?.next_before; // 前面的变了，翻过的那几页就接不上了
  const next = turned ? older.next : (data?.next_before ?? null);
  const more = async () => {
    if (!next || !data) return;
    setBusy(true);
    setTrouble(null);
    try {
      const page = await listServiceAlerts({ state, before: next });
      setOlder({ items: [...(turned ? older.items : []), ...page.items], next: page.next_before, after: data.next_before });
    } catch (failure) {
      setTrouble(problemMessage(failure));
    } finally {
      setBusy(false);
    }
  };
  const items = [...(data?.items ?? []), ...(turned ? older.items : [])];
  return (
    <>
      <SecTitle>{t(state)}</SecTitle>
      {first.loading && <Loading />}
      <Failure message={first.error} />
      {data && (items.length ? <Group>{items.map((alert) => <AlertRow key={alert.alert_id} alert={alert} />)}</Group> : <Empty icon={BellRing}>{t(`${state}Empty`)}</Empty>)}
      {next && (
        <div className="mt-3 text-center">
          <Button small kind="plain" disabled={busy} onClick={() => void more()}>
            {busy && <Spinner />}
            {t("older")}
          </Button>
        </div>
      )}
      <Failure message={trouble} />
    </>
  );
}

export default function ServiceAlertsPage() {
  const t = useTranslations("admin.serviceAlerts");
  return (
    <Page title={t("title")} back="/me/admin/services" sub={t("hint")}>
      <AlertList state="open" />
      <AlertList state="recovered" />
    </Page>
  );
}
