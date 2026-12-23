"use client";

// 搬过来的正在整理：在做哪一步、做到哪了（写好的字是服务端给的），能取消。
import { useTranslations } from "next-intl";

import type { MemoryImport } from "@/api/generated/model";
import { Bar, Button, Spinner } from "@/components/ui";

export function SortingImport({ view, onCancel }: { view: MemoryImport; onCancel: () => void }) {
  const t = useTranslations("memory.import");
  const { progress } = view;
  return (
    <div className="card looking">
      <Spinner large />
      <div role="status">
        <div className="b">{view.title}</div>
        <p className="sub mt-1.5">{view.note}</p>
      </div>
      {progress && (
        <div className="w-full max-w-xs">
          {progress.total > 1 && <Bar ratio={progress.done / progress.total} />}
          <p className="cap mt-1.5">{progress.label}</p>
        </div>
      )}
      <Button small onClick={onCancel}>
        {t("cancel")}
      </Button>
    </div>
  );
}
