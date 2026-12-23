"use client";

// 设置页的「怎么找你」：安静时段（几点到几点、关掉、回到默认）、每一类走哪条路、要办的几点催。改一项交一项，马上生效。
// 名字、可选的几条路、哪条是默认、说明都照服务端给的。
import clsx from "clsx";
import { useTranslations } from "next-intl";
import { useEffect, useState } from "react";

import type { OutreachKindSetting, OutreachQuietHours, OutreachSettingsUpdate } from "@/api/generated/model";
import { fieldProblemsOf, problemMessage, type FieldProblems } from "@/api/problem";
import { showToast } from "@/components/overlay";
import { Button, Card, Failure, Field, Loading, SecTitle, Toggle } from "@/components/ui";
import { useRereading } from "@/lib/rereading";
import { useOutreachSettings } from "@/stores/outreachSettings";

// 改一项：在改的时候不能再点；说得出是哪一项不对的（problems）写在那一项下面，别的说一声
function useChange() {
  const [busy, setBusy] = useState(false);
  const [problems, setProblems] = useState<FieldProblems>({});
  const change = async (update: OutreachSettingsUpdate) => {
    setBusy(true);
    setProblems({});
    try {
      await useOutreachSettings.getState().change(update);
      return true;
    } catch (failure) {
      const fields = fieldProblemsOf(failure);
      setProblems(fields);
      if (!Object.keys(fields).length) showToast(problemMessage(failure));
      return false;
    } finally {
      setBusy(false);
    }
  };
  return { change, busy, problems };
}

function QuietHoursCard({ quiet }: { quiet: OutreachQuietHours }) {
  const t = useTranslations("settings.outreach");
  const tc = useTranslations("common");
  const { change, busy, problems } = useChange();
  const [draft, setDraft] = useState<{ start?: string; end?: string }>({}); // 改了还没存的；没动的那一头跟着服务端
  const start = draft.start ?? quiet.start;
  const end = draft.end ?? quiet.end;
  const dirty = start !== quiet.start || end !== quiet.end;
  const save = async (update: NonNullable<OutreachSettingsUpdate["quiet_hours"]>) => {
    if (await change({ quiet_hours: update })) setDraft({});
  };
  return (
    <Card>
      <form
        className="stack"
        onSubmit={(event) => {
          event.preventDefault();
          if (dirty && start && end) void save({ ...(start !== quiet.start && { start }), ...(end !== quiet.end && { end }) }); // 只交改了的那一头
        }}
      >
        <div className="between">
          <div>
            <div className="b">{t("quietHours")}</div>
            <div className="sub num">{quiet.label}</div>
          </div>
          <Toggle on={quiet.enabled} disabled={busy} label={t("quietHours")} onChange={(enabled) => void save({ enabled })} />
        </div>
        {quiet.enabled && (
          <>
            <div className="grid grid-cols-2 gap-3">
              <Field label={t("from")} error={problems["/quiet_hours/start"]}>
                <input className="input num" type="time" value={start} onChange={(event) => setDraft({ ...draft, start: event.target.value })} />
              </Field>
              <Field label={t("to")} error={problems["/quiet_hours/end"]}>
                <input className="input num" type="time" value={end} onChange={(event) => setDraft({ ...draft, end: event.target.value })} />
              </Field>
            </div>
            <p className="cap">{t("zone", { zone: quiet.time_zone })}</p>
          </>
        )}
        <p className="cap">{quiet.note}</p>
        {(dirty || !quiet.is_default) && (
          <div className="card-acts">
            {dirty && quiet.enabled && (
              <Button small kind="solid" type="submit" disabled={busy || !start || !end}>
                {tc("save")}
              </Button>
            )}
            {!quiet.is_default && (
              <Button small kind="plain" disabled={busy} onClick={() => void save({ use_default: true })}>
                {t("useDefault")}
              </Button>
            )}
          </div>
        )}
      </form>
    </Card>
  );
}

function KindCard({ kind }: { kind: OutreachKindSetting }) {
  const t = useTranslations("settings.outreach");
  const { change, busy } = useChange();
  const [choosing, setChoosing] = useState<string | null>(null); // 刚点的那条路：服务端还没答，先画上
  const route = choosing ?? kind.route;
  const save = async (update: { route: string } | { use_default: true }) => {
    setChoosing("route" in update ? update.route : kind.default_route);
    await change({ kinds: [{ kind: kind.kind, ...update }] });
    setChoosing(null);
  };
  return (
    <Card>
      <fieldset className="route-choice stack" style={{ gap: 10 }} aria-busy={busy}>
        <legend className="b mb-2">{kind.label}</legend>
        <div className="wrap">
          {kind.options.map((option) => (
            <label key={option.route} className={clsx("chip", option.route === route && "on")}>
              <input type="radio" name={`route-${kind.kind}`} value={option.route} checked={option.route === route} onChange={() => void save({ route: option.route })} />
              {option.route === kind.default_route ? t("defaultOption", { label: option.label }) : option.label}
            </label>
          ))}
        </div>
        <p className="cap">{kind.note}</p>
        {!kind.is_default && (
          <div className="card-acts">
            <Button small kind="plain" disabled={busy} onClick={() => void save({ use_default: true })}>
              {t("useDefault")}
            </Button>
          </div>
        )}
      </fieldset>
    </Card>
  );
}

export function OutreachSettingsSection() {
  const t = useTranslations("settings.outreach");
  const { settings, error, load } = useOutreachSettings();
  useEffect(() => void load(), [load]);
  useRereading(load); // 在别的窗口、对着家里的 haro 说一句也能改
  return (
    <>
      <SecTitle>{t("title")}</SecTitle>
      {!settings && !error && <Loading />}
      <Failure message={error} />
      {settings && (
        <>
          <QuietHoursCard quiet={settings.quiet_hours} />
          {settings.kinds.map((kind) => (
            <KindCard key={kind.kind} kind={kind} />
          ))}
          {settings.todo_nag_note && (
            <Card title={t("nags")}>
              <div>{settings.todo_nag_note}</div>
            </Card>
          )}
        </>
      )}
    </>
  );
}
