// 主人直接改字：只记动过的几项（没动的跟着最新的那一版走），存的时候照接口的样子交。
import type { Mail, MailAddress, MailEdit, MailRecipient } from "@/api/generated/model";
import type { FieldProblems } from "@/api/problem";

export const addressFields = ["to", "cc"] as const;
export type AddressField = (typeof addressFields)[number];
export type MailField = AddressField | "subject" | "body";

export interface TouchedFields {
  to?: string[]; // 一个地址一行，可以有空的
  cc?: string[];
  subject?: string;
  body?: string;
}

export interface MailDraft {
  base: Mail; // 照着哪一版改的
  touched: TouchedFields;
  message: string | null; // 没存成的说明
  problems: FieldProblems; // 哪一项不对（位置是交上去的那份里的）
}

export const addressesOf = (recipients: MailRecipient[]): string[] => recipients.map((recipient) => recipient.address);

// valueOf 是框里现在写着的：动过的照他写的，没动过的是 mail 上的
export const listOf = (draft: MailDraft, mail: Mail, field: AddressField): string[] => draft.touched[field] ?? addressesOf(mail[field]);
export const textOf = (draft: MailDraft, mail: Mail, field: "subject" | "body"): string => draft.touched[field] ?? mail[field];

const sameList = (one: string[], other: string[]) => one.length === other.length && one.every((address, index) => address === other[index]);

// 显示的名字只在地址没变时留着：换了地址，原来的名字多半就不是这个人了
function namedAddress(address: string, mail: Mail): MailAddress {
  const kept = [...mail.to, ...mail.cc].find((recipient) => recipient.address.toLowerCase() === address.toLowerCase());
  return { address, ...(kept?.name && { name: kept.name }) };
}

// editOf 是要交的：和 mail（最新的那一版）不一样的几项；没有要改的是 null
export function editOf(draft: MailDraft, mail: Mail): MailEdit | null {
  const edit: MailEdit = { version: mail.version };
  for (const field of addressFields) {
    const written = listOf(draft, mail, field).map((address) => address.trim()).filter(Boolean);
    if (!sameList(written, addressesOf(mail[field]))) edit[field] = written.map((address) => namedAddress(address, mail));
  }
  if (textOf(draft, mail, "subject") !== mail.subject) edit.subject = draft.touched.subject;
  if (textOf(draft, mail, "body") !== mail.body) edit.body = draft.touched.body;
  return Object.keys(edit).length > 1 ? edit : null;
}

// alreadySaved 判断这一版是不是就是刚才交的那些（没收到回答时用）：空白服务端会收拾，不计较
export function alreadySaved(edit: MailEdit, mail: Mail): boolean {
  if (mail.version <= edit.version) return false;
  const plain = (text: string) => text.replace(/\s+/g, " ").trim();
  const lists = addressFields.every((field) => !edit[field] || sameList(edit[field].map(({ address }) => address.toLowerCase()), addressesOf(mail[field]).map((address) => address.toLowerCase())));
  return lists && (["subject", "body"] as const).every((field) => edit[field] === undefined || plain(edit[field]) === plain(mail[field]));
}

// changedElsewhere 是他动过、别处也改了的几项：两份都要给他看
export function changedElsewhere(draft: MailDraft, latest: Mail): MailField[] {
  const lists = addressFields.filter((field) => draft.touched[field] && !sameList(addressesOf(draft.base[field]), addressesOf(latest[field])));
  const texts = (["subject", "body"] as const).filter((field) => draft.touched[field] !== undefined && draft.base[field] !== latest[field]);
  return [...lists, ...texts];
}

// addressProblem 是第 row 行的说明：交的时候空行去掉了，位置要换算回来
export function addressProblem(draft: MailDraft, mail: Mail, field: AddressField, row: number): string | undefined {
  const rows = listOf(draft, mail, field);
  if (!rows[row]?.trim()) return undefined;
  const index = rows.slice(0, row).filter((address) => address.trim()).length;
  return draft.problems[`/${field}/${index}/address`] ?? draft.problems[`/${field}/${index}`];
}
