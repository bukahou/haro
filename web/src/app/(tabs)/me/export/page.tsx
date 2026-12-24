"use client";

// 导出全部数据：里面有什么、没有什么，要多久、留多久；在做的隔几秒看一次；做好了下载，过了时候、没做成的再做一份。
// 能不能做、为什么不能、每种状态怎么说都由服务端写好。做的时候能离开，做好了 haro 会来说（「找你的」）。
import { PackageOpen, RefreshCw } from "lucide-react";
import { useTranslations } from "next-intl";
import { useCallback, useEffect, useState } from "react";

import { discardDataExport, getDataExport, startDataExport } from "@/api/generated/me/me";
import type { DataExport } from "@/api/generated/model";
import { DownloadExport } from "@/components/account/DownloadExport";
import { NoteSections } from "@/components/NoteSections";
import { confirmDialog, showToast } from "@/components/overlay";
import { Banner, Button, Card, Empty, Failure, Loading, Page, Spinner } from "@/components/ui";
import { useAction, useApi } from "@/lib/useApi";
import { useRereading } from "@/lib/rereading";
import { useClientConfig } from "@/stores/clientConfig";
import { useExportDownload } from "@/stores/exportDownload";

const loadExport = () => getDataExport();

function ExportCard({ made, reload }: { made: DataExport; reload: () => Promise<boolean> }) {
  const t = useTranslations("export");
  const common = useTranslations("common");
  const running = made.state === "running";
  const downloading = useExportDownload((state) => state.exportId === made.export_id && (state.phase === "running" || state.phase === "broken")); // 这时旁边有「不下了」
  const discard = () =>
    confirmDialog({
      title: t("discardTitle"),
      body: t("discardBody"),
      confirm: t("discard"),
      cancel: common("cancel"),
      run: async () => {
        await discardDataExport();
        if (useExportDownload.getState().exportId === made.export_id) useExportDownload.getState().cancel();
        showToast(t("discarded"));
        await reload();
      },
    });
  return (
    <Card title={t("latest")}>
      <div className="stack">
        <div role="status" aria-busy={running}>
          <div className="b hstack">
            {running && <Spinner />}
            {made.label}
          </div>
          {made.note && <p className="sub mt-1">{made.note}</p>}
        </div>
        {made.state === "ready" && <DownloadExport ready={made} />}
        {(running || made.state === "ready") && !downloading && (
          <div>
            <Button small kind="plain" onClick={discard}>
              {t("discard")}
            </Button>
          </div>
        )}
      </div>
    </Card>
  );
}

export default function ExportPage() {
  const t = useTranslations("export");
  const { data, error, loading, reload } = useApi(loadExport);
  const config = useClientConfig((state) => state.config);
  const [asked, setAsked] = useState(false); // 点过一次：没做成的说明写在按钮下面
  const start = useAction(startDataExport, useCallback(() => void reload(), [reload]));
  useRereading(reload); // 过了时候、在别处不要了
  const made = data?.export ?? null;
  const refreshSeconds = made?.refresh_after_seconds;
  useEffect(() => {
    if (!refreshSeconds) return;
    const timer = setTimeout(() => void reload(), refreshSeconds * 1000);
    return () => clearTimeout(timer);
  }, [refreshSeconds, data, error, reload]); // 每读一次重新算；没读到的也接着问
  const begin = async () => {
    setAsked(true);
    if (!(await start.act())) await reload();
  };
  const pressStart = () =>
    made?.state === "ready"
      ? confirmDialog({ title: t("againTitle"), body: t("againBody"), confirm: t("again"), cancel: t("keepIt"), kind: "solid", run: async () => void (await begin()) })
      : void begin();
  if (config && !config.features.data_export) {
    return (
      <Page title={t("title")} back="/me">
        <Empty icon={PackageOpen}>{t("closed")}</Empty>
      </Page>
    );
  }
  return (
    <Page title={t("title")} back="/me" sub={t("hint")}>
      {loading && <Loading lines={5} />}
      <Failure message={error} />
      {data && (
        <div className="stack">
          {made && <ExportCard made={made} reload={reload} />}
          <Card>
            <div className="stack">
              <NoteSections sections={data.sections} />
              <p className="sub">{data.keep_note}</p>
              {data.blocked_note && made?.state !== "running" && <Banner>{data.blocked_note}</Banner>}
              {asked && <Failure message={start.error} />}
              {made?.state !== "running" && (
                <div>
                  <Button kind={made?.state === "ready" ? "outline" : "solid"} icon={made ? RefreshCw : PackageOpen} disabled={start.busy || !data.can_start} onClick={pressStart}>
                    {start.busy && <Spinner />}
                    {t(made ? "again" : "start")}
                  </Button>
                </div>
              )}
            </div>
          </Card>
        </div>
      )}
    </Page>
  );
}
