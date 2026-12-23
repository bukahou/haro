"use client";

// 开着固定支出那几页时：清单、能选的几项读一次，在别处改了、每分钟、回到窗口时重新读。
import { useEffect } from "react";

import { useRereading } from "@/lib/rereading";
import { useChanges } from "@/stores/changes";
import { useFixedCosts } from "@/stores/fixedCosts";

const load = () => void useFixedCosts.getState().load();

export function useFixedCostList() {
  const touched = useChanges((changes) => changes.touched);
  useEffect(load, [touched]);
  useRereading(load);
}
