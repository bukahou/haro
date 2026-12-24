// 测试用的一封邮件：等着点发送的；能点什么跟着状态走（和服务端一样），要看哪一项就改哪一项。
import type { Mail, MailRecipient } from "@/api/generated/model";

export const recipientOf = (address: string, more: Partial<MailRecipient> = {}): MailRecipient => ({ address, name: null, marks: [], ...more });

const labels: Record<string, string> = { waiting: "等你点发送", sending: "正在发", sent: "发出去了", failed: "没发出去", unknown: "不知道发出去没有", expired: "过期了，没有发", discarded: "不要了，没有发", superseded: "有新的一版了" };

export function mailOf(id: string, more: Partial<Mail> = {}): Mail {
  const state = more.state ?? "waiting";
  const waiting = state === "waiting";
  return {
    mail_id: id, version: 1, state, state_label: labels[state] ?? state, state_note: null, origin_label: "你刚才说的", to: [recipientOf("wang@example.com", { name: "小王" })], cc: [], subject: "周末", body: "周六去爬山吗",
    reply_to: null, notices: [], written_label: "haro 写的，15:20", expires_at: waiting ? new Date(Date.now() + 600_000).toISOString() : null, expires_note: waiting ? "15:30 前没点就作废" : null,
    sent_at: ["sending", "sent", "failed", "unknown"].includes(state) ? "2026-12-24T06:21:00Z" : null, conversation_id: "c1", conversation_title: "约小王", mail_url: null,
    can_send: waiting, can_edit: ["waiting", "expired", "failed", "discarded"].includes(state), can_discard: waiting, can_retry: ["expired", "failed"].includes(state), retry_label: ["expired", "failed"].includes(state) ? "再拿出来看看" : null,
    can_delete: ["sent", "failed", "unknown", "expired", "discarded"].includes(state), ...more,
  };
}
