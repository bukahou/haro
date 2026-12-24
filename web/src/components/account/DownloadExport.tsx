"use client";

// 下载做好的那一份导出：边下边存，写着下了几成；断了自己接着下，接不上的能点一下再接；没下成照实写。
import { Check, Download, X } from "lucide-react";
import { useTranslations } from "next-intl";

import type { DataExport } from "@/api/generated/model";
import { Banner, Bar, Button, Failure } from "@/components/ui";
import { sizeText } from "@/lib/sizeText";
import { useExportDownload, type ExportDownloadState } from "@/stores/exportDownload";

export function DownloadExport({ ready }: { ready: DataExport }) {
  return <DownloadView ready={ready} download={useExportDownload()} />;
}

// download 是正在下的那一份：不是 ready 这一份的（又做了新的）当成没下过
export function DownloadView({ ready, download }: { ready: DataExport; download: ExportDownloadState }) {
  const t = useTranslations("export");
  const phase = download.exportId === ready.export_id ? download.phase : "idle";
  const { progress } = download;
  const share = progress?.total ? progress.received / progress.total : 0;
  const percent = Math.min(100, Math.floor(share * 100));
  if (phase === "running" || phase === "broken") {
    return (
      <div className="stack" style={{ gap: 10 }}>
        <div role="progressbar" aria-label={t("downloading")} aria-valuemin={0} aria-valuemax={100} aria-valuenow={percent}>
          <Bar ratio={share} warn={phase === "broken"} />
        </div>
        <div className="between flex-wrap">
          <span className="sub num" role="status">
            {phase === "broken" ? t("broken") : progress?.waiting ? t("waiting") : t("downloading")}
            {progress && ` ${t("received", { received: sizeText(progress.received), total: sizeText(progress.total), percent })}`}
          </span>
          <span className="hstack">
            {phase === "broken" && (
              <Button small kind="solid" onClick={() => void download.resume()}>
                {t("resume")}
              </Button>
            )}
            <Button small kind="plain" icon={X} onClick={download.cancel}>
              {t("stop")}
            </Button>
          </span>
        </div>
        <p className="cap">{t("keepOpen")}</p>
        {download.kind === "memory" && <p className="cap">{t("inMemory")}</p>}
      </div>
    );
  }
  return (
    <div className="stack" style={{ gap: 10 }}>
      {phase === "done" && (
        <Banner tone="accent" icon={Check}>
          <div role="status">{t(download.kind === "disk" ? "savedToFile" : "savedToDownloads")}</div>
        </Banner>
      )}
      {phase === "failed" && <Failure message={t("failed", { reason: download.error ?? "" })} />}
      <div>
        <Button kind={phase === "done" ? "outline" : "solid"} icon={Download} onClick={() => void download.start(ready)}>
          {t(phase === "idle" ? "download" : "downloadAgain")}
        </Button>
      </div>
    </div>
  );
}
