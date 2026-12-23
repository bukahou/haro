"use client";

// 开着盯着的那几页时：清单和能选的几项读一次，在别处改了、每分钟、回到窗口时重新读。
import { useEffect } from "react";

import { useRereading } from "@/lib/rereading";
import { useChanges } from "@/stores/changes";
import { useWatches } from "@/stores/watches";

const load = () => void useWatches.getState().load();

export function useWatchList() {
  const touched = useChanges((changes) => changes.touched);
  useEffect(load, [touched]);
  useRereading(load);
}
