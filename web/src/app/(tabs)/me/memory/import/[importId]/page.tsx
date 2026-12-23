"use client";

// 搬过来的一份：正在整理（能取消，离开再回来还在）→ 一条一条看、改、去掉 → 存 → 能一次撤掉。标题、说明、按钮上的字都是服务端给的。
import { Check } from "lucide-react";
import { useTranslations } from "next-intl";
import { useParams, useRouter } from "next/navigation";
import { useEffect, useRef } from "react";

import type { MemoryImport } from "@/api/generated/model";
import { ChangeCard } from "@/components/changes/ChangeCard";
import { DraftRow } from "@/components/memory/DraftRow";
import { useMemoryImport } from "@/components/memory/useMemoryImport";
import { confirmDialog, showToast } from "@/components/overlay";
import { Banner, Bar, Button, Empty, Failure, Group, Loading, Page, SecTitle, Spinner } from "@/components/ui";
import { problemMessage } from "@/api/problem";
import { usePasted } from "@/stores/pasted";

function Sorting({ view, onCancel }: { view: MemoryImport; onCancel: () => void }) {
  const t = useTranslations("memory.import");
  const { progress } = view;
  return (
    <div className="card looking">
      <Spinner large />
      <div role="status">
        <div className="b">{view.title}</div>
        <p className="sub mt-1.5">{view.note}</p>
      </div>
      {progress && progress.total > 1 && (
        <div className="w-full max-w-xs">
          <Bar ratio={progress.done / progress.total} />
          <p className="cap mt-1.5">{t("progress", { done: progress.done, total: progress.total })}</p>
        </div>
      )}
      <Button small onClick={onCancel}>
        {t("cancel")}
      </Button>
    </div>
  );
}

function ImportView({ importId }: { importId: string }) {
  const t = useTranslations("memory.import");
  const common = useTranslations("common");
  const router = useRouter();
  const { view, error, gone, choosing, saving, edit, choose, save, discard } = useMemoryImport(importId);
  const top = useRef<HTMLDivElement>(null);
  const state = view?.state;
  useEffect(() => {
    if (state === "ready" || state === "saved") usePasted.getState().set(""); // 整理好了：粘贴的原文用不着了
    if (state === "saved") top.current?.focus();
  }, [state]);
  if (gone) {
    return (
      <Empty>
        <p>{t("gone")}</p>
        <div className="mt-3">
          <Button small href="/me/memory">
            {t("back")}
          </Button>
        </div>
      </Empty>
    );
  }
  if (!view) return error ? <Failure message={error} /> : <Loading />;
  const cancel = async () => {
    try {
      await discard();
      showToast(t("cancelled"));
      router.replace("/me/memory/import");
    } catch (failure) {
      showToast(problemMessage(failure));
    }
  };
  if (view.state === "sorting") {
    return (
      <>
        <Failure message={error} />
        <Sorting view={view} onCancel={() => void cancel()} />
      </>
    );
  }
  if (view.saved) {
    return (
      <div className="stack" ref={top} tabIndex={-1} style={{ outline: "none" }}>
        <Banner tone="accent" icon={Check}>
          <span role="status">{view.saved.note}</span>
        </Banner>
        <ChangeCard change={view.saved.change} />
        <div>
          <Button small kind="solid" href="/me/memory">
            {t("back")}
          </Button>
        </div>
      </div>
    );
  }
  if (view.state !== "ready") {
    return (
      <div className="stack">
        <Banner tone="danger">
          <div className="b">{view.title}</div>
          <div>{view.note}</div>
        </Banner>
        <div>
          <Button small kind="solid" href="/me/memory/import">
            {t("again")}
          </Button>
        </div>
      </div>
    );
  }
  const groups = view.groups.map(({ key, title }) => ({ key, title }));
  const choosingAny = Object.keys(choosing).length > 0;
  const askDiscard = () =>
    confirmDialog({
      title: t("discardTitle"),
      body: t("discardBody"),
      confirm: t("discard"),
      cancel: common("cancel"),
      run: async () => {
        await discard();
        showToast(t("discarded"));
        router.replace("/me/memory");
      },
    });
  return (
    <>
      <h2 className="text-lg font-semibold">{view.title}</h2>
      <p className="sub mt-1">{view.note}</p>
      {view.withheld_note && (
        <div className="mt-3">
          <Banner>{view.withheld_note}</Banner>
        </div>
      )}
      {view.groups
        .filter((group) => group.items.length > 0)
        .map((group) => (
          <section key={group.key}>
            <SecTitle>{group.title}</SecTitle>
            <Group>
              {group.items.map((item) => (
                <DraftRow
                  key={item.draft_item_id}
                  item={item}
                  groups={groups}
                  chosen={choosing[item.draft_item_id] ?? item.choice}
                  onChoose={(choice) => void choose(item.draft_item_id, choice)}
                  onEdit={(patch) => edit(item.draft_item_id, patch)}
                />
              ))}
            </Group>
          </section>
        ))}
      <div className="import-bar">
        {view.notice && <Banner tone={view.can_save ? "warn" : "danger"}>{view.notice}</Banner>}
        <Failure message={error} />
        <div className="hstack">
          <Button kind="solid" disabled={!view.can_save || saving || choosingAny} onClick={() => void save()}>
            {saving && <Spinner />}
            {view.save_label}
          </Button>
          <Button kind="plain" disabled={saving} onClick={askDiscard}>
            {t("discard")}
          </Button>
        </div>
      </div>
    </>
  );
}

export default function MemoryImportPage() {
  const t = useTranslations("memory.import");
  const { importId } = useParams<{ importId: string }>();
  return (
    <Page title={t("title")} back="/me/memory">
      <ImportView key={importId} importId={importId} />
    </Page>
  );
}
