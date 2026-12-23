"use client";

// 登录回来：服务端把令牌放在 # 后面（不发给服务器、不进日志），失败时是 ?oidc_error=<错误码>。
// 成功：存下令牌、把地址栏里的令牌擦掉、进聊天；失败：带着错误码回登录页，由登录页按码说明。
import { useTranslations } from "next-intl";
import { useRouter } from "next/navigation";
import { useEffect } from "react";

import { takeLoginStarted } from "@/api/config";
import { callbackResult } from "@/auth/callbackResult";
import { useSession } from "@/auth/session";

export default function AuthCallback() {
  const t = useTranslations("callback");
  const router = useRouter();
  const signIn = useSession((state) => state.signIn);

  useEffect(() => {
    const result = callbackResult(window.location.href, takeLoginStarted());
    window.history.replaceState(null, "", window.location.pathname); // 令牌不留在地址栏和历史记录里
    if ("tokens" in result) {
      signIn(result.tokens);
      router.replace("/chat");
    } else {
      router.replace(`/login?${new URLSearchParams({ error: result.error }).toString()}`);
    }
  }, [router, signIn]);

  return (
    <p className="hstack sub p-6">
      <span className="spin" aria-hidden />
      {t("working")}
    </p>
  );
}
