"use client";

// 登录后各页共用的外壳：没登录的回登录页（读回令牌之后才判断）。
import { useRouter } from "next/navigation";
import { useEffect } from "react";

import { closingPath } from "@/api/closing";
import { useSignedIn } from "@/auth/useSignedIn";
import { AppShell } from "@/components/shell/AppShell";
import { useClosed } from "@/stores/closing";

export default function TabsLayout({ children }: { children: React.ReactNode }) {
  const router = useRouter();
  const { hydrated, signedIn } = useSignedIn();
  useEffect(() => {
    if (hydrated && !signedIn) {
      router.replace(useClosed.getState().closed ? closingPath : "/login"); // 刚在这里注销的：还要看完服务端最后说的那几句
    }
  }, [hydrated, signedIn, router]);
  if (!hydrated || !signedIn) {
    return null;
  }
  return <AppShell>{children}</AppShell>;
}
