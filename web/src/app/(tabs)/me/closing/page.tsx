"use client";

// 注销账号（还没注销时）：会发生什么、想留一份先去导出；再输一次显示名称才点得了。会怎样、能不能、要输什么都由服务端写好。
// 注销以后、正在注销时登录回来看到的是另一页（/closing，不在外壳里：别的接口都不给用了）。
import { UserX } from "lucide-react";
import { useTranslations } from "next-intl";
import { useState } from "react";

import { getAccountClosing } from "@/api/generated/me/me";
import type { AccountClosing } from "@/api/generated/model";
import { fieldProblemsOf, problemMessage } from "@/api/problem";
import { NoteSections } from "@/components/NoteSections";
import { Banner, Button, Card, Failure, Field, ListRow, Group, Loading, Page, Spinner } from "@/components/ui";
import { useApi } from "@/lib/useApi";
import { useClientConfig } from "@/stores/clientConfig";
import { useClosed } from "@/stores/closing";

const loadClosing = () => getAccountClosing();

function CloseForm({ confirmName, reload }: { confirmName: string; reload: () => Promise<boolean> }) {
  const t = useTranslations("closing");
  const [typed, setTyped] = useState("");
  const [busy, setBusy] = useState(false);
  const [problems, setProblems] = useState<Record<string, string>>({});
  const [trouble, setTrouble] = useState<string | null>(null);
  const matches = typed.trim() === confirmName.trim();
  const close = async () => {
    setBusy(true);
    setTrouble(null);
    setProblems({});
    try {
      await useClosed.getState().close(typed.trim());
    } catch (failure) {
      const fields = fieldProblemsOf(failure);
      setProblems(fields);
      if (!Object.keys(fields).length) setTrouble(problemMessage(failure));
      setBusy(false);
      await reload(); // 改过名字的；没收到回答、其实已经注销了的：令牌不能用了，会回登录页
    }
  };
  return (
    <form
      className="card stack"
      onSubmit={(event) => {
        event.preventDefault();
        if (matches && !busy) void close();
      }}
    >
      <Field label={t("typeName", { name: confirmName })} error={problems["/display_name"]}>
        <input className="input" value={typed} autoComplete="off" autoCapitalize="none" spellCheck={false} disabled={busy} onChange={(event) => setTyped(event.target.value)} />
      </Field>
      <Failure message={trouble} />
      <div className="wrap items-center">
        <Button kind="danger" type="submit" icon={UserX} disabled={!matches || busy}>
          {busy && <Spinner />}
          {t(busy ? "closing" : "close")}
        </Button>
        {busy && (
          <span className="cap" role="status">
            {t("closingHint")}
          </span>
        )}
      </div>
    </form>
  );
}

function ClosingContents({ page, reload }: { page: AccountClosing; reload: () => Promise<boolean> }) {
  const t = useTranslations("closing");
  const exports = useClientConfig((state) => state.config?.features.data_export ?? false);
  return (
    <div className="stack">
      {page.blocked_note && <Banner>{page.blocked_note}</Banner>}
      {page.sections.length > 0 && (
        <Card>
          <div className="stack">
            <NoteSections sections={page.sections} />
          </div>
        </Card>
      )}
      {exports && page.can_close && (
        <Group>
          <ListRow href="/me/export" title={t("exportFirst")} sub={t("exportFirstHint")} />
        </Group>
      )}
      {page.can_close && page.confirm_name && <CloseForm confirmName={page.confirm_name} reload={reload} />}
    </div>
  );
}

export default function CloseAccountPage() {
  const t = useTranslations("closing");
  const { data, error, loading, reload } = useApi(loadClosing);
  return (
    <Page title={data?.title ?? t("title")} back="/me">
      {loading && <Loading lines={5} />}
      <Failure message={error} />
      {data && <ClosingContents page={data} reload={reload} />}
    </Page>
  );
}
