"use client";

// 搬过来的草稿里的一条：要不要记上、改内容和放哪一组；和已经记着的一样、不一样的，把原来那条摆出来让他选。能选哪几种、按钮上的字都是服务端给的。
import clsx from "clsx";
import { Check, Pencil } from "lucide-react";
import { useTranslations } from "next-intl";
import { useState } from "react";

import type { MemoryDraftItem, MemoryDraftItemUpdate } from "@/api/generated/model";
import { IconButton, Seg, Tag } from "@/components/ui";

import { MemoryForm, type GroupName } from "./MemoryForm";
import type { Trouble } from "./useMemoryImport";

interface DraftRowProps {
  item: MemoryDraftItem;
  groups: GroupName[];
  chosen: string; // 现在选的（刚点了还没有回答的也算）
  onChoose: (choice: string) => void;
  onEdit: (patch: MemoryDraftItemUpdate) => Promise<Trouble | null>;
}

export function DraftRow({ item, groups, chosen, onChoose, onEdit }: DraftRowProps) {
  const t = useTranslations("memory.import");
  const [editing, setEditing] = useState(false);
  if (editing) {
    return (
      <div className="memory-row">
        <MemoryForm
          item={item}
          groups={groups}
          onCancel={() => setEditing(false)}
          onSave={async (patch) => {
            const trouble = await onEdit(patch);
            if (!trouble) setEditing(false);
            return trouble;
          }}
        />
      </div>
    );
  }
  const dropped = chosen === "skip";
  const plain = !item.relation && item.choices.length === 2;
  const text = (
    <span className="memory-main">
      <span className={clsx("memory-text", dropped && "mut")}>{item.text}</span>
      {item.carry_label && (
        <span className="memory-meta">
          <Tag tone="accent">{item.carry_label}</Tag>
        </span>
      )}
    </span>
  );
  return (
    <div className="memory-row draft-row">
      <div className="memory-line">
        {plain ? (
          <label className="draft-pick">
            <input type="checkbox" checked={!dropped} aria-label={`${t("keep")}：${item.text}`} onChange={() => onChoose(item.choices.find((choice) => choice.value !== chosen)?.value ?? chosen)} />
            <span className="box" aria-hidden>
              <Check size={14} strokeWidth={3} />
            </span>
            {text}
          </label>
        ) : (
          text
        )}
        <IconButton icon={Pencil} label={t("edit")} muted size={18} onClick={() => setEditing(true)} />
      </div>
      {item.relation && (
        <div className="draft-relation">
          <span className={clsx("cap", item.relation.kind === "conflict" && "wrn")}>{item.relation.label}</span>
          <span className="memory-text sub">{item.relation.text}</span>
        </div>
      )}
      {!plain && <Seg value={chosen} options={item.choices} onChange={onChoose} />}
    </div>
  );
}
