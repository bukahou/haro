"use client";

// 在屏幕上出现过就算看过：露出来一截、窗口又看得见时交给 saw 记一笔（攒一批再交给服务端，由各自的 store 管）。
import { useEffect } from "react";

const shownPixels = 40; // 露出这么多才算：刚擦着边的不算

// id 是哪一条；null = 没有对着哪一条（还没出的简报），不用记。saw 要是稳定的函数（store 里的）
export function useSeen(box: React.RefObject<HTMLElement | null>, id: string | null, seen: boolean, saw: (id: string) => void) {
  useEffect(() => {
    const element = box.current;
    if (seen || id === null || !element) return;
    let inView = false;
    const note = () => {
      if (inView && document.visibilityState === "visible") saw(id);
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
  }, [box, id, seen, saw]);
}
