"use client";

// 搬过来：粘贴一段文字，交给服务端整理（在后台做，离开再回来还在）。一次一份：上一份还没了结的，先去看那一份。
import { ClipboardPaste, ShieldCheck } from "lucide-react";
import { useTranslations } from "next-intl";
import { useRouter } from "next/navigation";
import { useState } from "react";

import { startMemoryImport } from "@/api/generated/memory/memory";
import { fieldProblemsOf, problemMessage } from "@/api/problem";
import { useMemoryPage } from "@/components/memory/useMemoryPage";
import { Banner, Button, Failure, Field, Group, ListRow, Page, Spinner } from "@/components/ui";
import { charsLeft } from "@/lib/charsLeft";
import { useClientConfig } from "@/stores/clientConfig";
import { usePasted } from "@/stores/pasted";

export default function ImportPage() {
  const t = useTranslations("memory");
  const router = useRouter();
  const { page } = useMemoryPage();
  const max = useClientConfig((state) => state.config?.limits.memory_import_max_chars);
  const { text, set } = usePasted();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [problem, setProblem] = useState<string | null>(null);
  const left = charsLeft(text, max);
  const open = page?.import && page.import.state !== "failed" ? page.import : null; // 没整理成的不挡着再来一份
  const start = async () => {
    setBusy(true);
    setError(null);
    setProblem(null);
    try {
      const started = await startMemoryImport({ text });
      router.replace(`/me/memory/import/${started.import_id}`);
    } catch (failure) {
      const field = fieldProblemsOf(failure)["/text"];
      if (field) setProblem(field);
      else setError(problemMessage(failure));
      setBusy(false);
    }
  };
  return (
    <Page title={t("import.title")} back="/me/memory" sub={t("import.hint")}>
      {open && (
        <div className="mb-3">
          <Group>
            <ListRow href={`/me/memory/import/${open.import_id}`} icon={ClipboardPaste} title={open.title} sub={open.note ?? t("import.openOne")} />
          </Group>
        </div>
      )}
      <form
        className="card stack"
        style={{ gap: 14 }}
        onSubmit={(event) => {
          event.preventDefault();
          void start();
        }}
      >
        <Field label={t("import.label")} error={problem} note={left !== null && (left < 0 ? t("charsOver", { count: -left }) : t("charsLeft", { count: left }))}>
          <textarea className="input" style={{ minHeight: 240 }} value={text} placeholder={t("import.placeholder")} onChange={(event) => set(event.target.value)} />
        </Field>
        <Banner tone="accent" icon={ShieldCheck}>
          {t("import.privacy")}
        </Banner>
        <Failure message={error} />
        <div>
          <Button kind="solid" type="submit" disabled={busy || !text.trim() || (left !== null && left < 0) || !!open}>
            {busy && <Spinner />}
            {t("import.start")}
          </Button>
        </div>
      </form>
    </Page>
  );
}
