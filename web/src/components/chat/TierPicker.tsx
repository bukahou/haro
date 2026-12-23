"use client";

// 用哪一档回答（日常、难题……）的开关：页头上写着现在这一档，点开能换这条对话的，或者只换下一句的。名字、说明、现在用不用得了、
// 换过去大约多少钱都是服务端给的，点开时重新取；只有一档可选的账号看不到它。
import clsx from "clsx";
import { ChevronDown, X } from "lucide-react";
import { useTranslations } from "next-intl";
import { useEffect, useId, useState } from "react";

import type { AnswerTier, AnswerTierList } from "@/api/generated/model";
import { problemMessage } from "@/api/problem";
import { closeDialog, openDialog, showToast } from "@/components/overlay";
import { Button, Failure, Spinner } from "@/components/ui";
import { useAction } from "@/lib/useApi";
import { choiceOf, knownTier, useTiers } from "@/stores/tiers";

interface TierPickerProps {
  conversationId?: string; // 还没建的新对话没有
  current: AnswerTier; // 这条对话现在用的
  onKeep: (tier: AnswerTier) => void | Promise<void>; // 这条对话以后都用；换不成的抛错
  onNext: (tier: AnswerTier) => void; // 只用在下一句
}

export function TierPicker({ conversationId, current, onKeep, onNext }: TierPickerProps) {
  const t = useTranslations("chat.tier");
  const choices = useTiers((state) => state.choices);
  const [reading, setReading] = useState(false);
  useEffect(() => void useTiers.getState().load(), [conversationId]);
  const label = choiceOf(choices, knownTier(current))?.label;
  if (choices.length < 2 || !label) return null;
  const open = async () => {
    if (reading) return; // 不用 disabled：点着的按钮一禁用，焦点就丢了，关掉框以后回不来
    setReading(true);
    try {
      const list = await useTiers.getState().readFor(conversationId);
      const now = knownTier(conversationId === undefined ? current : list.current); // 可能在别的设备上换过
      openDialog({ title: t("title"), body: <TierChooser list={list} now={now} onKeep={onKeep} onNext={onNext} />, buttons: [] });
    } catch (failure) {
      showToast(problemMessage(failure));
    } finally {
      setReading(false);
    }
  };
  return (
    <button type="button" className={clsx("chip tier-chip", knownTier(current) !== "daily" && "on")} aria-haspopup="dialog" aria-label={t("open", { tier: label })} title={t("open", { tier: label })} aria-busy={reading} onClick={() => void open()}>
      {label}
      {reading ? <Spinner /> : <ChevronDown size={14} aria-hidden />}
    </button>
  );
}

export function TierChooser({ list, now, onKeep, onNext }: { list: AnswerTierList; now: AnswerTier } & Pick<TierPickerProps, "onKeep" | "onNext">) {
  const t = useTranslations("chat.tier");
  const common = useTranslations("common");
  const name = useId();
  const [picked, setPicked] = useState(now);
  const { act: change, busy, error } = useAction(async (tier: AnswerTier) => onKeep(tier));
  const label = choiceOf(list.choices, picked)?.label ?? "";
  const note = picked === now ? null : choiceOf(list.choices, picked)?.switch_note;
  const canKeep = list.can_change !== false;
  const keep = async () => {
    if (!(await change(picked))) return; // 换不成：原因写在框里
    closeDialog();
    showToast(t("kept", { tier: label }));
  };
  return (
    <div className="stack">
      <fieldset className="tier-list" disabled={busy}>
        <legend className="sr-only">{t("title")}</legend>
        {list.choices.map((choice) => {
          const usable = choice.available || choice.tier === now; // 现在用着的那一档到上限了：照样标着，只是不能再选别的用不了的
          return (
            <label key={choice.tier} className={clsx("tier-option", picked === choice.tier && "on", !usable && "off")}>
              <input type="radio" name={name} checked={picked === choice.tier} disabled={!usable} onChange={() => setPicked(choice.tier)} />
              <span className="grow">
                <span className="b text-ink">{choice.label}</span>
                {choice.tier === now && <span className="cap"> · {t("now")}</span>}
                <span className="sub block">{choice.description}</span>
                {choice.reason && <span className="cap wrn block">{choice.reason}</span>}
              </span>
            </label>
          );
        })}
      </fieldset>
      <div role="status">{note && <p className="tier-note">{note}</p>}</div>
      {!canKeep && <p className="cap">{t("fixed", { tier: choiceOf(list.choices, now)?.label ?? "" })}</p>}
      <Failure message={error} />
      <div className="row-btns">
        <Button small kind="plain" disabled={busy} onClick={closeDialog}>
          {common("cancel")}
        </Button>
        <Button
          small
          disabled={busy || picked === now}
          onClick={() => {
            onNext(picked);
            closeDialog();
          }}
        >
          {t("next")}
        </Button>
        {canKeep && (
          <Button small kind="solid" disabled={busy || picked === now} onClick={() => void keep()}>
            {t("keep")}
          </Button>
        )}
      </div>
    </div>
  );
}

// 输入框上面的一条：只有下一句用哪一档，点 × 照这条对话的
export function NextTierNote({ tier, onClear }: { tier: AnswerTier; onClear: () => void }) {
  const t = useTranslations("chat.tier");
  const label = useTiers((state) => choiceOf(state.choices, knownTier(tier))?.label ?? "");
  return (
    <div className="following">
      <span className="ell grow" role="status">
        {t("nextNote", { tier: label })}
      </span>
      <button type="button" className="icon-btn mut" onClick={onClear} aria-label={t("clearNext")} title={t("clearNext")}>
        <X size={16} />
      </button>
    </div>
  );
}
