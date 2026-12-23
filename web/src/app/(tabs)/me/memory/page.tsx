"use client";

// 「haro 记得的」：关于你的事合成的一页（见 MemoryContents），能搜，能把别处记着的搬过来。
import { ClipboardPaste, Search } from "lucide-react";
import { useTranslations } from "next-intl";
import { useCallback, useState } from "react";

import { searchMemory } from "@/api/generated/memory/memory";
import type { GroupName } from "@/components/memory/MemoryForm";
import { MemoryContents } from "@/components/memory/MemoryContents";
import { MemoryRow } from "@/components/memory/MemoryRow";
import { SearchField } from "@/components/SearchField";
import { Button, Empty, Failure, Group, Loading, Page } from "@/components/ui";
import { useApi } from "@/lib/useApi";
import { useClientConfig } from "@/stores/clientConfig";
import { useMemory } from "@/stores/memory";

// 搜到的（服务端按文字和按意思找，合在一起；自己写的大段给对得上的那几行）
function SearchResults({ q, groups, onWritten }: { q: string; groups: GroupName[]; onWritten: (group: string) => void }) {
  const t = useTranslations("memory");
  const { data, error, loading } = useApi(useCallback(() => searchMemory({ q }), [q]), { live: true });
  if (loading && !data) return <Loading />;
  if (error) return <Failure message={error} />;
  if (!data?.items.length) return <Empty icon={Search}>{t("searchNone", { q })}</Empty>;
  return (
    <Group>
      {data.items.map((item) => (
        <MemoryRow key={item.item_id} item={item} groups={groups} onWritten={onWritten} />
      ))}
    </Group>
  );
}

export default function MemoryPage() {
  const t = useTranslations("memory");
  const [q, setQ] = useState("");
  const [at, setAt] = useState<string | null>(() => (typeof window === "undefined" ? null : window.location.hash.slice(1) || null));
  const groups = useMemory((state) => state.page?.groups);
  const importing = useClientConfig((state) => state.config?.limits.memory_import_max_chars !== undefined);
  return (
    <Page
      title={t("title")}
      back="/me"
      sub={t("hint")}
      actions={
        importing && (
          <Button small href="/me/memory/import" icon={ClipboardPaste}>
            {t("import.open")}
          </Button>
        )
      }
    >
      <SearchField key={q ? "found" : "all"} initial={q} placeholder={t("searchPlaceholder")} onSearch={setQ} />
      {q ? (
        <SearchResults
          key={q}
          q={q}
          groups={groups ?? []}
          onWritten={(group) => {
            setAt(group);
            setQ("");
          }}
        />
      ) : (
        <MemoryContents at={at} />
      )}
    </Page>
  );
}
