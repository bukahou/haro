"use client";

// 清单里的一条固定支出：是什么、多少、多久一次、下一次哪天；停了的写状态。字都是服务端写好的，点了进详情。
import { ChevronRight, Repeat } from "lucide-react";
import Link from "next/link";

import type { FixedCost } from "@/api/generated/model";
import { Ico, Tag } from "@/components/ui";

export function FixedCostRow({ fixedCost }: { fixedCost: FixedCost }) {
  const active = fixedCost.state === "active";
  return (
    <Link href={`/expenses/fixed/${fixedCost.fixed_cost_id}`} className="row fixed-cost-row">
      <Ico icon={Repeat} tone={active ? "accent" : "neutral"} />
      <span className="grow">
        <span className="between" style={{ alignItems: "flex-start" }}>
          <span className="b two-lines">{fixedCost.name}</span>
          {!active && <Tag>{fixedCost.state_label}</Tag>}
        </span>
        <span className="num two-lines">{fixedCost.amount_label}</span>
        <span className="cap block">{[fixedCost.repeat_label, fixedCost.next_label].filter(Boolean).join(" · ")}</span>
      </span>
      <span className="chev">
        <ChevronRight size={18} aria-hidden />
      </span>
    </Link>
  );
}
