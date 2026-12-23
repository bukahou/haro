"use client";

// 在屏幕上出现过就算看过：露出来一截、窗口又看得见时记一笔，攒一批由 stores/outreach.ts 交。
import { useEffect } from "react";

import type { Outreach } from "@/api/generated/model";
import { useOutreach } from "@/stores/outreach";

const shownPixels = 40; // 露出这么多才算：刚擦着边的不算

export function useSeen(box: React.RefObject<HTMLElement | null>, { outreach_id: id, seen }: Outreach) {
  useEffect(() => {
    const element = box.current;
    if (seen || !element) return;
    let inView = false;
    const note = () => {
      if (inView && document.visibilityState === "visible") useOutreach.getState().saw(id);
    };
    const observer = new IntersectionObserver(
      ([entry]) => {
        inView = entry.isIntersecting;
        note();
      },
      { rootMargin: `-${shownPixels}px 0px` },
    );
    observer.observe(element);
    document.addEventListener("visibilitychange", note);
    return () => {
      observer.disconnect();
      document.removeEventListener("visibilitychange", note);
    };
  }, [box, id, seen]);
}
