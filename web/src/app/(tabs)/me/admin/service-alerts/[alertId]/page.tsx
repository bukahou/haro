"use client";

// 服务说的一件事。标题、正文是对方写的：只当纯文字画，⛔ 不当 Markdown，里面的网址不变成链接；去哪看只有服务端核对过的那一个网址，旁边写着是哪个网站。
import { ExternalLink } from "lucide-react";
import { useTranslations } from "next-intl";
import { useParams } from "next/navigation";
import { useCallback } from "react";

import { getServiceAlert } from "@/api/generated/admin/admin";
import { severityTone, stateTone } from "@/components/services/alertTone";
import { Banner, Card, Failure, KV, KVRow, Loading, Page, Tag } from "@/components/ui";
import { useTimeFormat } from "@/lib/format";
import { useRereading } from "@/lib/rereading";
import { useApi } from "@/lib/useApi";
import { webLink } from "@/lib/webLink";

export default function ServiceAlertPage() {
  const t = useTranslations("admin.serviceAlerts");
  const time = useTimeFormat();
  const alertId = Number(useParams<{ alertId: string }>().alertId);
  const { data: alert, error, loading, reload } = useApi(useCallback(() => getServiceAlert(alertId), [alertId]));
  useRereading(reload);
  const link = webLink(alert?.url);
  return (
    <Page title={t("detail")} back="/me/admin/service-alerts">
      {loading && <Loading />}
      <Failure message={error} />
      {alert && (
        <div className="stack">
          {alert.note && (
            <Banner>
              <span className="whitespace-pre-line">{alert.note}</span>
            </Banner>
          )}
          <Card>
            <div className="stack">
              <div className="b text-lg break-words">{alert.title}</div>
              <div className="wrap">
                <Tag tone={stateTone(alert)}>{alert.state_label}</Tag>
                <Tag tone={severityTone(alert)}>{alert.severity_label}</Tag>
              </div>
              {alert.body && <div className="mail-text">{alert.body}</div>}
              {link && (
                <a className="btn sm mail-send" href={link.href} target="_blank" rel="noopener noreferrer nofollow">
                  <ExternalLink size={16} aria-hidden />
                  {t("visit", { host: link.host })}
                </a>
              )}
              <KV>
                <KVRow label={t("from")}>{alert.service_name}</KVRow>
                {alert.started_at && <KVRow label={t("started")}>{time.dateTime(alert.started_at)}</KVRow>}
                {alert.recovered_at && <KVRow label={t("recoveredAt")}>{time.dateTime(alert.recovered_at)}</KVRow>}
              </KV>
              <p className="cap">{alert.last_received_label}</p>
            </div>
          </Card>
          <p className="cap">{t("theirWords", { name: alert.service_name })}</p>
        </div>
      )}
    </Page>
  );
}
