"use client";

// 开着记忆这几页时：读一次，在别处改了（对话里记下的、撤销的）、每分钟、回到窗口时重新读。
import { useEffect } from "react";

import { useRereading } from "@/lib/rereading";
import { useChanges } from "@/stores/changes";
import { useMemory } from "@/stores/memory";

const load = () => void useMemory.getState().load();

export function useMemoryPage() {
  const touched = useChanges((changes) => changes.touched);
  useEffect(load, [touched]);
  useRereading(load);
  return useMemory();
}
