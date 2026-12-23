// 测试用的「haro 记得的」：一条、一页、搬过来的一份；要看哪一项就改哪一项。
import type { MemoryDraftItem, MemoryImport, MemoryItem, MemoryPage } from "@/api/generated/model";

export const itemOf = (id: string, more: Partial<MemoryItem> = {}): MemoryItem => ({
  item_id: id, group: "habits", text: id, origin: "haro", origin_label: "haro 自己记的", recorded_at: "2026-12-20T03:00:00Z", edited_at: null, source: null, source_label: null,
  carry: "none", carry_label: null, is_new: false, can_edit: true, can_move: true, can_remove: true, removed_at: null, restorable_until: null, notice: null, ...more,
});

const names: Record<string, string> = { you: "你", home: "家里", habits: "习惯和喜好", recent: "最近在忙", kept: "记下的东西" };
const writtenOf = (field: string, text = "") => ({ field, title: field === "owner" ? "关于你" : "关于这个家", text, max_chars: 20_000, origin: "owner", origin_label: "你写的", updated_at: null });

export const pageOf = (items: MemoryItem[], more: Partial<MemoryPage> = {}): MemoryPage => ({
  auto: { enabled: true, title: "haro 自己记", note: "已经记下的照样用" },
  recent: { title: "最近新记的", note: "不对的去掉就行", unseen: items.filter((item) => item.is_new).length, items: items.filter((item) => item.is_new) },
  groups: Object.entries(names).map(([key, title]) => ({
    key, title, texts: key === "you" ? [writtenOf("owner")] : key === "home" ? [writtenOf("household")] : [], items: items.filter((item) => item.group === key && !item.removed_at),
  })),
  removed: { title: "去掉的", note: "30 天内能找回", items: items.filter((item) => item.removed_at) },
  resident_usage: { used_chars: 0, max_chars: 1500, note: null }, attention: null, import: null, ...more,
});

export const draftOf = (id: string, more: Partial<MemoryDraftItem> = {}): MemoryDraftItem => ({
  draft_item_id: id, text: `第 ${id} 条`, group: "habits", carry: "none", carry_label: null, choice: "add", choices: [{ value: "add", label: "记上" }, { value: "skip", label: "不要" }], relation: null, ...more,
});

export const importOf = (state: string, items: MemoryDraftItem[] = [], more: Partial<MemoryImport> = {}): MemoryImport => ({
  import_id: "i1", state, revision: 0, title: `整理出 ${items.length} 条`, note: null, progress: null, withheld_note: null, notice: null, can_save: state === "ready", save_label: "存这几条", saved: null,
  expires_at: "2026-12-31T00:00:00Z", groups: Object.entries(names).map(([key, title]) => ({ key, title, items: items.filter((item) => item.group === key) })), ...more,
});
