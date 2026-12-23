// 改一条记忆（或者搬过来的草稿里的一条）时交什么：只交改了的几项。背景（carry 是 always）改不了什么时候带着，框里不给那一项。
export const carries = ["essential", "usual", "none"] as const;
export type Carry = (typeof carries)[number];

export interface Editable {
  text: string;
  group: string;
  carry: string;
}

export type ItemPatch = Partial<Editable>;

// patchOf 是要交的几项；什么都没改是 null
export function patchOf(item: Editable, draft: Editable): ItemPatch | null {
  const text = draft.text.trim();
  const patch: ItemPatch = {
    ...(text !== item.text && { text }),
    ...(draft.group !== item.group && { group: draft.group }),
    ...(draft.carry !== item.carry && { carry: draft.carry }),
  };
  return Object.keys(patch).length ? patch : null;
}

// 一组先摆几条，点「再看」时多摆几条：几百条一下子全画出来，手机上会卡
export const shownAtOnce = 40;
