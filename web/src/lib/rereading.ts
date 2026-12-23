"use client";

// 停在这一页时隔一会儿再读一次：写着「今天」「过期几天」「几点前有效」的，过了半夜、过了时间、在家里或手机上改了都会变。
import { useEffect } from "react";

const everyMillis = 60_000;
// 切回来时浏览器会接连报两次（看得见了、窗口到前面来了）：只读一次
const sameReturnMillis = 1000;

// keepRereading 每分钟读一次、回到这个窗口时马上读一次；看不见的时候不读。交回停的办法。
export function keepRereading(read: () => void): () => void {
  let last = 0;
  const readIfVisible = () => {
    if (document.visibilityState !== "visible" || Date.now() - last < sameReturnMillis) return;
    last = Date.now();
    read();
  };
  const timer = setInterval(readIfVisible, everyMillis);
  document.addEventListener("visibilitychange", readIfVisible);
  window.addEventListener("focus", readIfVisible);
  return () => {
    clearInterval(timer);
    document.removeEventListener("visibilitychange", readIfVisible);
    window.removeEventListener("focus", readIfVisible);
  };
}

// read 要是稳定的函数（useCallback、store 里的）
export function useRereading(read: () => void) {
  useEffect(() => keepRereading(read), [read]);
}
