"use client";

// 连接器：这个账号自己接的外部服务（邮箱这类）。接好、开着的工具，打字时和声纹认出是你的语音里 haro 都能用来回答；别的账号看不到。
// 添加 / 重新接入时服务端给去对方那里同意的地址，在当前页打开；同意完对方跳回服务端，服务端再跳回这一页（带 result、connector）。
// 状态、默认开哪些工具、名字都由服务端给，这里只显示、开关。
import { Plug, RefreshCw, Trash2 } from "lucide-react";
import { useTranslations } from "next-intl";
import { useRouter, useSearchParams } from "next/navigation";
import { Suspense, useEffect, useState } from "react";

import { addConnector, authorizeConnector, listConnectors, removeConnector, setConnectorTools } from "@/api/generated/connectors/connectors";
import type { Connector, ConnectorCallbackResult, ConnectorPreset, ConnectorStatus } from "@/api/generated/model";
import { fieldProblemsOf, problemMessage } from "@/api/problem";
import { confirmDialog, showToast } from "@/components/overlay";
import { Banner, Button, Card, Empty, Failure, Field, IconButton, Loading, Note, Page, SecTitle, Tag, Toggle, type TagTone } from "@/components/ui";
import { useTimeFormat } from "@/lib/format";
import { useApi } from "@/lib/useApi";
import { useClientConfig } from "@/stores/clientConfig";

const loadConnectors = () => listConnectors();

const statusTone: Record<ConnectorStatus, TagTone> = {
  connected: "accent",
  authorization_pending: "neutral",
  authorization_denied: "warn",
  authorization_expired: "warn",
  unreachable: "danger",
};

// openAuthorization 去对方那里同意（当前页跳过去；同意完服务端跳回这一页）。
function openAuthorization(url: string) {
  window.location.assign(url);
}

function ConnectorCard({ connector, reload }: { connector: Connector; reload: () => void }) {
  const t = useTranslations("connectors");
  const tc = useTranslations("common");
  const time = useTimeFormat();
  const [busy, setBusy] = useState(false);
  const run = async (action: () => Promise<unknown>) => {
    setBusy(true);
    try {
      await action();
    } catch (failure) {
      showToast(problemMessage(failure));
    } finally {
      setBusy(false);
    }
  };
  const reconnect = () =>
    run(async () => {
      const { authorize_url } = await authorizeConnector(connector.id, { client: "web" });
      openAuthorization(authorize_url);
    });
  const toggle = (name: string, enabled: boolean) =>
    run(async () => {
      await setConnectorTools(connector.id, { tools: [{ name, enabled }] });
      reload();
    });
  return (
    <Card>
      <div className="between" style={{ alignItems: "flex-start" }}>
        <div className="grow">
          <div className="hstack">
            <span className="b">{connector.name}</span>
            <Tag tone={statusTone[connector.status]}>{t(`status.${connector.status}`)}</Tag>
          </div>
          <div className="cap mt-0.5 break-all">{connector.url}</div>
          {connector.connected_at && <div className="cap">{t("connectedAt", { time: time.relative(connector.connected_at) })}</div>}
          {connector.last_used_at ? (
            <div className="cap">{t("lastUsed", { time: time.relative(connector.last_used_at), tool: connector.last_used_tool ?? "" })}</div>
          ) : (
            connector.connected_at && <div className="cap">{t("neverUsed")}</div>
          )}
        </div>
        <IconButton
          icon={Trash2}
          label={t("remove")}
          muted
          size={18}
          onClick={() =>
            confirmDialog({
              title: t("removeTitle", { name: connector.name }),
              body: t("removeConfirm"),
              confirm: t("remove"),
              cancel: tc("cancel"),
              run: async () => {
                await removeConnector(connector.id);
                showToast(t("removed"));
                reload();
              },
            })
          }
        />
      </div>
      {(connector.status !== "connected" || connector.send_note) && (
        <div className="mt-3">
          {connector.status_note && <Note>{connector.status_note}</Note>}
          {connector.send_note && <Banner>{connector.send_note}</Banner>}
          <div className="mt-2">
            <Button small kind="solid" icon={RefreshCw} disabled={busy} onClick={() => void reconnect()}>
              {t("reconnect")}
            </Button>
          </div>
        </div>
      )}
      {connector.tools.length > 0 && (
        <div className="mt-3 stack" style={{ gap: 10 }}>
          <div className="cap">{t("toolsHint")}</div>
          {connector.tools_note && <div className="cap">{connector.tools_note}</div>}
          {connector.tools.map((tool) => (
            <div key={tool.name} className="between" style={{ alignItems: "flex-start", gap: 12 }}>
              <div className="grow">
                <div className="hstack">
                  <span className="num">{tool.title ?? tool.name}</span>
                  {tool.read_only ? <Tag>{t("readOnly")}</Tag> : tool.requires_confirmation && <Tag tone="warn">{t("needsConfirm")}</Tag>}
                </div>
                {tool.description && <div className="cap line-clamp-2">{tool.description}</div>}
                {(tool.unavailable_note ?? tool.adjusted_note) && <div className="cap">{tool.unavailable_note ?? tool.adjusted_note}</div>}
              </div>
              <Toggle on={tool.enabled} disabled={busy} label={tool.name} onChange={(on) => void toggle(tool.name, on)} />
            </div>
          ))}
        </div>
      )}
    </Card>
  );
}

function PresetRow({ preset, onAdd, busy }: { preset: ConnectorPreset; onAdd: () => void; busy: boolean }) {
  const t = useTranslations("connectors");
  return (
    <div className="row" style={{ cursor: "default", alignItems: "flex-start" }}>
      <span className="ico">
        <Plug size={18} aria-hidden />
      </span>
      <div className="grow">
        <div className="b">{preset.name}</div>
        <div className="cap">{preset.description}</div>
        {!preset.available && <div className="cap wrn mt-0.5">{t("notRegistered")}</div>}
      </div>
      {preset.added ? (
        <Tag>{t("added")}</Tag>
      ) : (
        <Button small kind="solid" disabled={busy || !preset.available} onClick={onAdd}>
          {t("connect")}
        </Button>
      )}
    </div>
  );
}

function AddPanel({ presets, connected, reload }: { presets: ConnectorPreset[]; connected: number; reload: () => void }) {
  const t = useTranslations("connectors");
  const max = useClientConfig((state) => state.config?.limits.connectors_max);
  const [url, setUrl] = useState("");
  const [busy, setBusy] = useState(false);
  const [urlError, setUrlError] = useState<string | null>(null);
  const [refusal, setRefusal] = useState<string | null>(null); // 没加上的原因（接满了、对方连不上……），服务端写好的
  const add = async (input: { preset?: string; url?: string }) => {
    setBusy(true);
    setUrlError(null);
    setRefusal(null);
    try {
      const started = await addConnector({ ...input, client: "web" });
      if (started.authorize_url) {
        openAuthorization(started.authorize_url);
        return;
      }
      showToast(t("connectedNow", { name: started.connector.name }));
      setUrl("");
      reload();
    } catch (failure) {
      const fields = fieldProblemsOf(failure);
      if (input.url !== undefined && fields["/url"]) {
        setUrlError(fields["/url"]);
      } else {
        setRefusal(problemMessage(failure));
        reload(); // 接满了的：多半是在别处接的，这里的清单也重新读
      }
    } finally {
      setBusy(false);
    }
  };
  return (
    <>
      <SecTitle>{t("addTitle")}</SecTitle>
      {max !== undefined && <p className="cap mb-2 px-1">{t("counted", { count: connected, max })}</p>}
      {refusal && (
        <div className="mb-3" role="alert">
          <Failure message={refusal} />
        </div>
      )}
      {presets.length > 0 && (
        <div className="group">
          {presets.map((preset) => (
            <PresetRow key={preset.key} preset={preset} busy={busy} onAdd={() => void add({ preset: preset.key })} />
          ))}
        </div>
      )}
      <form
        className="card stack mt-3"
        style={{ gap: 10 }}
        onSubmit={(event) => {
          event.preventDefault();
          if (url.trim()) void add({ url: url.trim() });
        }}
      >
        <Field label={t("urlLabel")} note={t("urlHint")} error={urlError}>
          <input className="input" type="url" inputMode="url" placeholder="https://" value={url} maxLength={2048} onChange={(event) => setUrl(event.target.value)} />
        </Field>
        <div>
          <Button small kind="solid" type="submit" disabled={busy || !url.trim()}>
            {t("connect")}
          </Button>
        </div>
      </form>
    </>
  );
}

// useCallbackResult 是从对方那里跳回来时（地址上带着 result）：说一句结果，再把地址清干净。
function useCallbackResult(reload: () => void) {
  const t = useTranslations("connectors");
  const router = useRouter();
  const result = useSearchParams().get("result") as ConnectorCallbackResult | null;
  useEffect(() => {
    if (!result) return;
    showToast(t(`result.${result}`));
    router.replace("/me/connectors");
    reload();
  }, [result, router, reload, t]);
}

function ConnectorsPanel() {
  const t = useTranslations("connectors");
  const { data, error, loading, reload } = useApi(loadConnectors);
  useCallbackResult(reload);
  return (
    <Page title={t("title")} back="/me" sub={t("hint")}>
      {loading && <Loading />}
      <Failure message={error} />
      {data && (
        <>
          {data.connectors.length === 0 ? (
            <Empty icon={Plug}>{t("empty")}</Empty>
          ) : (
            <div className="stack" style={{ gap: 12 }}>
              {data.connectors.map((connector) => (
                <ConnectorCard key={connector.id} connector={connector} reload={reload} />
              ))}
            </div>
          )}
          <AddPanel presets={data.presets} connected={data.connectors.length} reload={reload} />
        </>
      )}
    </Page>
  );
}

export default function ConnectorsPage() {
  return (
    <Suspense>
      <ConnectorsPanel />
    </Suspense>
  );
}
