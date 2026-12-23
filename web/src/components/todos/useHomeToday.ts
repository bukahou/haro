"use client";

// 家里的今天（接口给的 TodoPage.today，和这台设备的日期可能不一样）；还没读到时先用这台设备的。
import { useEffect } from "react";

import { todayKey, type DayKey } from "@/lib/calendarDays";
import { useTodos } from "@/stores/todos";

export function useHomeToday(): DayKey {
  const today = useTodos((state) => state.pages.open?.today);
  useEffect(() => void useTodos.getState().load("open"), []);
  return today ?? todayKey();
}
