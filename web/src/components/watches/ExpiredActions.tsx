"use client";

// 「等你处理」里盯到期了的那一条：继续盯（从今天起重新算天数）、不盯了（从清单里拿掉，那一件还留在「盯着的」里）。做成了清单自己重读。
import { useTranslations } from "next-intl";

import { showToast } from "@/components/overlay";
import { Button, Spinner } from "@/components/ui";
import { useAccount } from "@/stores/account";
import { useWatches } from "@/stores/watches";

export function ExpiredActions({ watchId }: { watchId: number }) {
  const t = useTranslations("watches.expired");
  const acting = useWatches((state) => state.acting[watchId] ?? false);
  const answer = async (goOn: boolean) => {
    const store = useWatches.getState();
    const trouble = await (goOn ? store.setPaused(watchId, false) : store.letGo(watchId));
    showToast(trouble ?? t(goOn ? "goingOn" : "letGone"));
    void useAccount.getState().refresh(); // 侧栏上的数
  };
  return (
    <div className="card-acts pending-acts">
      <Button small disabled={acting} onClick={() => void answer(true)}>
        {acting && <Spinner />}
        {t("goOn")}
      </Button>
      <Button small kind="plain" disabled={acting} onClick={() => void answer(false)}>
        {t("letGo")}
      </Button>
    </div>
  );
}
