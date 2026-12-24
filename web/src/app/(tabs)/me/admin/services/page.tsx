"use client";

// 管理员：谁能找你。给集群里的服务发令牌（明文只在发的那次有）、作废、看最近一次用是什么时候；它们说过的事在另一页。
// 说明、能不能再发、最近一次用怎么写都照服务端给的。⛔ 很久没用过也不写成「一切正常」：没消息不等于没事。
import { BellRing } from "lucide-react";
import { useTranslations } from "next-intl";
import { useState } from "react";

import { createNotifyingService, listNotifyingServices, revokeNotifyingService } from "@/api/generated/admin/admin";
import type { CreatedNotifyingService, NotifyingService, NotifyingServices } from "@/api/generated/model";
import { fieldProblemsOf, problemMessage } from "@/api/problem";
import { CopyText } from "@/components/CopyText";
import { confirmDialog, showToast } from "@/components/overlay";
import { Banner, Button, Card, Empty, Failure, Field, Group, ListRow, Loading, Page, SecTitle, Tag } from "@/components/ui";
import { useRereading } from "@/lib/rereading";
import { useApi } from "@/lib/useApi";

const loadServices = () => listNotifyingServices();

function CreateForm({ page, reload }: { page: NotifyingServices; reload: () => void }) {
  const t = useTranslations("admin.services");
  const [name, setName] = useState("");
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState<{ name?: string; other?: string }>({});
  const [created, setCreated] = useState<CreatedNotifyingService | null>(null);
  const create = async () => {
    setBusy(true);
    setProblem({});
    try {
      setCreated(await createNotifyingService({ name: name.trim() }));
      setName("");
      reload();
    } catch (failure) {
      const fields = fieldProblemsOf(failure);
      setProblem(fields["/name"] ? { name: fields["/name"] } : { other: problemMessage(failure) });
    } finally {
      setBusy(false);
    }
  };
  return (
    <Card title={t("create")}>
      <form
        className="stack"
        onSubmit={(event) => {
          event.preventDefault();
          if (name.trim() && !busy) void create();
        }}
      >
        <Field label={t("name")} note={t("nameHint", { limit: page.name_max_length })} error={problem.name}>
          <input className="input" value={name} maxLength={page.name_max_length} autoComplete="off" placeholder={t("namePlaceholder")} disabled={!page.can_create} onChange={(event) => setName(event.target.value)} />
        </Field>
        {page.blocked_note && <Banner>{page.blocked_note}</Banner>}
        <Failure message={problem.other} />
        <div>
          <Button kind="solid" type="submit" disabled={busy || !page.can_create || !name.trim()}>
            {t("create")}
          </Button>
        </div>
      </form>
      {created && (
        <div className="banner a mt-3.5 flex-col" style={{ gap: 10 }} role="group" aria-label={t("token", { name: created.service.name })}>
          <div className="b">{t("token", { name: created.service.name })}</div>
          <CopyText value={created.token} />
          <div className="cap">{created.note}</div>
          <Button small onClick={() => setCreated(null)}>
            {t("tokenKept")}
          </Button>
        </div>
      )}
    </Card>
  );
}

function ServiceRow({ service, reload }: { service: NotifyingService; reload: () => void }) {
  const t = useTranslations("admin.services");
  const common = useTranslations("common");
  const revoke = () =>
    confirmDialog({
      title: t("revokeTitle", { name: service.name }),
      body: t("revokeBody"),
      confirm: t("revoke"),
      cancel: common("cancel"),
      run: async () => {
        await revokeNotifyingService(service.service_id);
        showToast(t("revoked", { name: service.name }));
        reload();
      },
    });
  return (
    <div className="row" style={{ cursor: "default" }}>
      <span className="grow">
        <span className="block break-all">{service.name}</span>
        <span className="cap block">{service.last_used_label}</span>
      </span>
      {service.active ? (
        <Button small kind="danger" label={t("revokeNamed", { name: service.name })} onClick={revoke}>
          {t("revoke")}
        </Button>
      ) : (
        <Tag>{service.revoked_label}</Tag>
      )}
    </div>
  );
}

export default function ServicesPage() {
  const t = useTranslations("admin.services");
  const { data, error, loading, reload } = useApi(loadServices);
  useRereading(reload); // 最近一次用
  return (
    <Page title={t("title")} back="/me">
      {loading && <Loading />}
      <Failure message={error} />
      {data && (
        <>
          <p className="sub page-sub whitespace-pre-line">{data.note}</p>
          <Group>
            <ListRow href="/me/admin/service-alerts" icon={BellRing} title={t("alerts")} sub={t("alertsHint")} />
          </Group>
          <SecTitle>{t("list")}</SecTitle>
          {data.services.length ? (
            <Group>
              {data.services.map((service) => (
                <ServiceRow key={service.service_id} service={service} reload={() => void reload()} />
              ))}
            </Group>
          ) : (
            <Empty>{t("empty")}</Empty>
          )}
          <div className="mt-4">
            <CreateForm page={data} reload={() => void reload()} />
          </div>
        </>
      )}
    </Page>
  );
}
