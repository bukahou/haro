"use client";

// 一组里的几条；多的先摆一部分，点「再看」接着摆（几百条一下子全画出来会卡）。
import { useTranslations } from "next-intl";
import { useState } from "react";

import type { MemoryItem } from "@/api/generated/model";
import { Button } from "@/components/ui";

import { shownAtOnce } from "./edits";

export function ItemList({ items, children }: { items: MemoryItem[]; children: (item: MemoryItem) => React.ReactNode }) {
  const t = useTranslations("memory");
  const [limit, setLimit] = useState(shownAtOnce);
  const left = items.length - limit;
  return (
    <>
      {items.slice(0, limit).map(children)}
      {left > 0 && (
        <div className="memory-row">
          <Button small kind="plain" onClick={() => setLimit(limit + shownAtOnce * 2)}>
            {t("more", { count: Math.min(left, shownAtOnce * 2) })}
          </Button>
        </div>
      )}
    </>
  );
}
