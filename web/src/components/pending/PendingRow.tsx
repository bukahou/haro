"use client";

// 「等你处理」的一行：什么事、说的是哪一个、几点前有效都是服务端写好的；这里只定图标和点了去哪一页。
// 不认识的种类照样显示；不认识要去的地方（或者没给编号）的不能点。在这里就能答的，下面直接给：盯到期了的、固定支出这次多少、要不要当固定支出。
import { Eye, Inbox, Mail, MonitorSmartphone, Receipt, Repeat, TriangleAlert, Users, type LucideIcon } from "lucide-react";

import type { PendingItem, PendingTarget } from "@/api/generated/model";
import { cardAnchor } from "@/components/chat/cardAnchor";
import { AskForm } from "@/components/fixedCosts/AskForm";
import { HintActions } from "@/components/fixedCosts/HintActions";
import { ListRow } from "@/components/ui";
import { ExpiredActions } from "@/components/watches/ExpiredActions";
import { useTimeFormat } from "@/lib/format";

const kindIcons: Record<string, LucideIcon> = { confirmation: TriangleAlert, terminal: MonitorSmartphone, account: Users, receipt: Receipt, watch: Eye, fixed_cost: Repeat, fixed_cost_hint: Repeat, mail: Mail };

export function pageOfTarget(target: PendingTarget | undefined): string | undefined {
  switch (target?.screen) {
    case "conversation":
      if (!target.conversation_id) return undefined;
      return `/chat/${encodeURIComponent(target.conversation_id)}${target.action_id ? `#${cardAnchor(target.action_id)}` : ""}`;
    case "receipt":
      return target.receipt_id && `/expenses/receipt/${encodeURIComponent(target.receipt_id)}`;
    case "terminal_approvals":
      return "/me/admin/terminals";
    case "accounts":
      return "/me/admin/accounts";
    case "watch":
      return target.watch_id === undefined ? undefined : `/me/watches/${target.watch_id}`;
    case "fixed_cost":
      return target.fixed_cost_id && `/expenses/fixed/${encodeURIComponent(target.fixed_cost_id)}`;
    case "fixed_costs":
      return "/expenses/fixed";
    case "mail":
      return target.mail_id && `/me/mails/${encodeURIComponent(target.mail_id)}?from=pending`;
  }
  return undefined;
}

// 在这里就能答的那几类下面的按钮；少了要用的（编号、哪一次、币种）就只能点进去
function actionsOf({ kind, title, detail, note, target }: PendingItem) {
  if (kind === "watch" && target?.watch_id !== undefined) return <ExpiredActions watchId={target.watch_id} />;
  if (kind === "fixed_cost" && target?.fixed_cost_id && target.due_on && target.currency) {
    return (
      <AskForm fixedCostId={target.fixed_cost_id} dueOn={target.due_on} what={[title, detail, note].filter(Boolean).join("，")} currency={target.currency} symbol={target.currency_symbol ?? target.currency} />
    );
  }
  if (kind === "fixed_cost_hint" && target?.hint_id) return <HintActions hintId={target.hint_id} />;
  return null;
}

export function PendingRow({ item }: { item: PendingItem }) {
  const time = useTimeFormat();
  const row = (
    <ListRow
      top
      href={pageOfTarget(item.target)}
      icon={kindIcons[item.kind] ?? Inbox}
      title={
        <span className="between" style={{ alignItems: "baseline" }}>
          <span className="b">{item.title}</span>
          <span className="cap shrink-0">{time.relative(item.at)}</span>
        </span>
      }
      sub={
        <>
          {item.detail && <span className="pending-detail">{item.detail}</span>}
          {item.note && <span className="block">{item.note}</span>}
        </>
      }
    />
  );
  const actions = actionsOf(item);
  if (!actions) return row;
  return (
    <div className="pending-answerable">
      {row}
      <div className="pending-acts">{actions}</div>
    </div>
  );
}
