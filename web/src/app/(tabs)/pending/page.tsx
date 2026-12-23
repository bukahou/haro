"use client";

// 等你处理：要确认的操作、小票，管理员还有新终端和新账号，都在这一处；点了去能处理的那一页。先后由服务端定（有时效的在前）。
import { CircleCheck } from "lucide-react";
import { useTranslations } from "next-intl";
import { useCallback } from "react";

import { listPending } from "@/api/generated/me/me";
import { PendingRow } from "@/components/pending/PendingRow";
import { Banner, Empty, Failure, Group, Loading, Page } from "@/components/ui";
import { useRereading } from "@/lib/rereading";
import { useApi } from "@/lib/useApi";
import { useAccount } from "@/stores/account";

const loadPending = () => listPending();

export default function PendingPage() {
  const t = useTranslations("pending");
  const { data, error, loading, reload } = useApi(loadPending, { live: true });
  useRereading(
    useCallback(() => {
      void reload();
      void useAccount.getState().refresh(); // 侧栏上的数跟着这一页
    }, [reload]),
  );
  return (
    <Page title={t("title")} sub={t("hint")}>
      {loading && <Loading />}
      <Failure message={error} />
      {data && (
        <>
          {data.unavailable.map((missing) => (
            <div key={missing.kind} className="mb-3">
              <Banner>{missing.note}</Banner>
            </div>
          ))}
          {data.items.length > 0 && (
            <Group>
              {data.items.map((item) => (
                <PendingRow key={item.pending_id} item={item} />
              ))}
            </Group>
          )}
          {data.total > data.items.length && <p className="cap mt-2.5">{t("notAllListed", { total: data.total, listed: data.items.length })}</p>}
          {!data.items.length && !data.unavailable.length && <Empty icon={CircleCheck}>{t("empty")}</Empty>}
        </>
      )}
    </Page>
  );
}
