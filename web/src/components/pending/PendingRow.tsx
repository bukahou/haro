"use client";

// 「等你处理」的一行：什么事、说的是哪一个、几点前有效都是服务端写好的；这里只定图标和点了去哪一页。
// 不认识的种类照样显示；不认识要去的地方（或者没给编号）的不能点。盯到期了的在这里就能答：下面两个按钮。
import { Eye, Inbox, MonitorSmartphone, Receipt, TriangleAlert, Users, type LucideIcon } from "lucide-react";

import type { PendingItem, PendingTarget } from "@/api/generated/model";
import { cardAnchor } from "@/components/chat/cardAnchor";
import { ListRow } from "@/components/ui";
import { ExpiredActions } from "@/components/watches/ExpiredActions";
import { useTimeFormat } from "@/lib/format";

const kindIcons: Record<string, LucideIcon> = { confirmation: TriangleAlert, terminal: MonitorSmartphone, account: Users, receipt: Receipt, watch: Eye };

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
  }
  return undefined;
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
  if (item.kind !== "watch" || item.target?.watch_id === undefined) return row;
  return (
    <div className="pending-watch">
      {row}
      <ExpiredActions watchId={item.target.watch_id} />
    </div>
  );
}
