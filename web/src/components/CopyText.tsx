"use client";

// 只显示一次的东西（邀请码、登录链接、令牌）：原文加一个复制的按钮；复制不成的写明要手动选。
import { Copy } from "lucide-react";
import { useTranslations } from "next-intl";

import { showToast } from "@/components/overlay";
import { Button } from "@/components/ui";

export function CopyText({ value, large }: { value: string; large?: boolean }) {
  const t = useTranslations("common");
  return (
    <div className="hstack w-full">
      <code className={large ? "num grow break-all text-xl tracking-widest" : "cap grow break-all"}>{value}</code>
      <Button small icon={Copy} onClick={() => void navigator.clipboard.writeText(value).then(() => showToast(t("copied")), () => showToast(t("copyFailed")))}>
        {t("copy")}
      </Button>
    </div>
  );
}
