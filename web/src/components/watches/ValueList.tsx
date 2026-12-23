"use client";

// 可以写几个的一项（发件人、标题里的词）：一格一个，填了一个才给加下一个。
import clsx from "clsx";
import { Plus, X } from "lucide-react";
import { useTranslations } from "next-intl";
import { useId } from "react";

import { Button, FieldError, IconButton } from "@/components/ui";

export function ValueList({ label, placeholder, values, error, onChange }: { label: string; placeholder: string; values: string[]; error: string | null; onChange: (values: string[]) => void }) {
  const t = useTranslations("watches.form");
  const id = useId();
  const add = () => {
    onChange([...values, ""]);
    setTimeout(() => document.getElementById(`${id}-${values.length}`)?.focus(), 0); // 画出来以后光标放进新的那一格
  };
  return (
    <div className={clsx("field", error && "invalid")} role="group" aria-label={label}>
      <span>{label}</span>
      {values.map((value, index) => (
        <div key={index} className="hstack">
          <input
            id={`${id}-${index}`}
            className="input"
            value={value}
            placeholder={index ? t("orAnother") : placeholder}
            aria-label={index ? t("nth", { label, number: index + 1 }) : label}
            aria-invalid={!!error}
            autoCapitalize="none"
            autoComplete="off"
            onChange={(event) => onChange(values.map((held, at) => (at === index ? event.target.value : held)))}
          />
          {values.length > 1 && <IconButton icon={X} label={t("removeValue", { value: value || t("nth", { label, number: index + 1 }) })} muted size={18} onClick={() => onChange(values.filter((_, at) => at !== index))} />}
        </div>
      ))}
      {!!values.at(-1)?.trim() && (
        <div>
          <Button small kind="plain" icon={Plus} onClick={add}>
            {t("addAnother")}
          </Button>
        </div>
      )}
      <FieldError message={error} />
    </div>
  );
}
