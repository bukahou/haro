"use client";

// 注销以后看到的那一页，两种来法：刚在这里注销的（服务端最后那次的回答，登录已经清掉）；到期以前用原来的方式登录回来的（别的接口都不给用，只能撤销或者退出）。
// 不在外壳里：外壳要读对话、账号，这时都是 403。在别的标签页、别的设备上撤销了的，这里隔一会儿也看得出来。
import { LogOut, Undo2, UserX } from "lucide-react";
import { useTranslations } from "next-intl";
import { useRouter } from "next/navigation";
import { useCallback, useEffect, useRef, useState } from "react";

import { getAccountClosing, undoAccountClosing } from "@/api/generated/me/me";
import type { AccountClosing } from "@/api/generated/model";
import { signOut } from "@/auth/logout";
import { useSignedIn } from "@/auth/useSignedIn";
import { NoteSections } from "@/components/NoteSections";
import { Banner, Button, Failure, Loading, Spinner } from "@/components/ui";
import { useRereading } from "@/lib/rereading";
import { useAction, useApi } from "@/lib/useApi";
import { useClosed } from "@/stores/closing";

const loadClosing = () => getAccountClosing();

function ClosingCard({ page, children }: { page: AccountClosing; children: React.ReactNode }) {
  const heading = useRef<HTMLHeadingElement>(null);
  useEffect(() => heading.current?.focus(), [page.title]); // 换成了另一种情形：读屏念出来
  return (
    <div className="card stack" style={{ gap: 16 }}>
      <h1 className="text-2xl font-semibold outline-none" ref={heading} tabIndex={-1}>
        {page.title}
      </h1>
      {page.problems.length > 0 && (
        <Banner>
          {page.problems.map((problem, index) => (
            <div key={index}>{problem}</div>
          ))}
        </Banner>
      )}
      {children}
      <NoteSections sections={page.sections} />
    </div>
  );
}

// 刚注销的：已经退出登录了，只剩看完和回登录页
function JustClosed({ page }: { page: AccountClosing }) {
  const t = useTranslations("closing");
  return (
    <ClosingCard page={page}>
      <Banner tone="accent" icon={UserX}>
        {t("signedOut")}
      </Banner>
      <div>
        <Button onClick={() => window.location.replace("/login")}>{t("toLogin")}</Button>
      </div>
    </ClosingCard>
  );
}

function WhileClosing() {
  const t = useTranslations("closing");
  const { data, error, loading, reload } = useApi(loadClosing);
  const [undone, setUndone] = useState<AccountClosing | null>(null);
  const undo = useAction(useCallback(async () => setUndone(await undoAccountClosing()), []), undefined);
  useRereading(reload);
  const start = () => window.location.replace("/chat"); // 整页来：外壳、对话都重新读
  const open = !undone && data?.state === "open"; // 在别处撤销了
  if (undone || open) {
    return (
      <ClosingCard page={undone ?? { ...data!, title: t("notClosing"), sections: [] }}>
        <div>
          <Button kind="solid" onClick={start}>
            {t("carryOn")}
          </Button>
        </div>
      </ClosingCard>
    );
  }
  return (
    <>
      {loading && <Loading lines={5} />}
      {!data && <Failure message={error} />}
      {data && (
        <ClosingCard page={data}>
          <p className="sub">{t("onlyThis")}</p>
          <Failure message={undo.error} />
          <div className="wrap">
            {data.can_undo && (
              <Button kind="solid" icon={Undo2} disabled={undo.busy} onClick={() => void undo.act().then((done) => done || reload())}>
                {undo.busy && <Spinner />}
                {t("undo")}
              </Button>
            )}
            <Button icon={LogOut} onClick={() => void signOut().then(() => window.location.replace("/login"))}>
              {t("signOut")}
            </Button>
          </div>
        </ClosingCard>
      )}
    </>
  );
}

export default function ClosingPage() {
  const router = useRouter();
  const { hydrated, signedIn } = useSignedIn();
  const closed = useClosed((state) => state.closed);
  useEffect(() => {
    if (hydrated && !signedIn && !closed) router.replace("/login");
  }, [hydrated, signedIn, closed, router]);
  return (
    <main className="mx-auto w-full max-w-[640px] p-4 sm:p-6">
      <div className="brand" style={{ marginBottom: 16 }}>
        haro
      </div>
      {closed ? <JustClosed page={closed} /> : hydrated && signedIn && <WhileClosing />}
    </main>
  );
}
