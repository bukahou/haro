"use client";

// 隐私政策（不用登录）：正文、可选的语言、天数、第三方服务、联系邮箱都由服务端给，这里只按段显示。
// 语言：地址上的 ?lang= 优先（可以直接分享某种语言的链接），没有时用浏览器的语言；切换时改地址。
import { CalendarClock, Mail } from "lucide-react";
import Link from "next/link";
import { useRouter, useSearchParams } from "next/navigation";
import { Suspense, useCallback, useSyncExternalStore } from "react";

import { getPrivacyPolicy } from "@/api/generated/about/about";
import { Failure, Loading } from "@/components/ui";
import { useApi } from "@/lib/useApi";

// languageName 是这种语言用它自己写的名字（中文、日本語、English）。
function languageName(code: string): string {
  try {
    return new Intl.DisplayNames([code], { type: "language" }).of(code) ?? code;
  } catch {
    return code;
  }
}

function formatDate(iso: string, language: string): string {
  const [year, month, day] = iso.split("-").map(Number);
  try {
    return new Intl.DateTimeFormat(language, { dateStyle: "long" }).format(new Date(year, month - 1, day));
  } catch {
    return iso;
  }
}

// PolicyContent 取 lang 这种语言的一份（lang 为空 = 让服务端按请求的语言挑）。
function PolicyContent({ lang }: { lang: string }) {
  const router = useRouter();
  const load = useCallback(() => getPrivacyPolicy(lang ? { lang } : undefined), [lang]);
  const policy = useApi(load);
  if (!policy.data) {
    return policy.loading ? <Loading lines={6} /> : <Failure message={policy.error} />;
  }
  const data = policy.data;
  return (
    <article className="stack" lang={data.language} style={{ gap: 16 }}>
      <div className="between wrap" style={{ gap: 12 }}>
        <h1 className="text-2xl font-semibold">{data.title}</h1>
        {data.available_languages.length > 1 && (
          <div className="seg" role="group">
            {data.available_languages.map((code) => (
              <button
                key={code}
                type="button"
                lang={code}
                className={code === data.language ? "on" : undefined}
                aria-pressed={code === data.language}
                onClick={() => router.replace(`/privacy?lang=${encodeURIComponent(code)}`)}
              >
                {languageName(code)}
              </button>
            ))}
          </div>
        )}
      </div>
      <p className="cap hstack" style={{ gap: 6 }}>
        <CalendarClock size={14} aria-hidden />
        {data.updated_label} {formatDate(data.updated_on, data.language)}
      </p>
      <p>{data.intro}</p>
      {data.sections.map((section) => (
        <section key={section.key} className="card stack" style={{ gap: 8 }}>
          <h2 className="text-lg font-semibold">{section.heading}</h2>
          {section.paragraphs.map((paragraph, index) => (
            <p key={index} style={{ overflowWrap: "anywhere" }}>
              {paragraph}
            </p>
          ))}
        </section>
      ))}
      {data.contact_email && (
        <a className="btn sm plain" href={`mailto:${data.contact_email}`} style={{ alignSelf: "flex-start" }}>
          <Mail size={16} aria-hidden />
          {data.contact_email}
        </a>
      )}
    </article>
  );
}

const noSubscription = () => () => {};
const browserLanguageNow = () => window.navigator.language || "";

// PrivacyPolicyView 定用哪种语言：地址上的优先，没有时等到了浏览器里取浏览器的语言（服务端渲染时没有 navigator）。
function PrivacyPolicyView() {
  const requested = useSearchParams().get("lang");
  const browserLanguage = useSyncExternalStore(noSubscription, browserLanguageNow, () => null);
  const lang = requested ?? browserLanguage;
  return lang === null ? <Loading lines={6} /> : <PolicyContent key={lang} lang={lang} />;
}

export default function PrivacyPage() {
  return (
    <main className="mx-auto w-full max-w-[760px] p-4 sm:p-6">
      <Link href="/" className="brand" style={{ display: "inline-block", marginBottom: 16 }}>
        haro
      </Link>
      <Suspense fallback={<Loading lines={6} />}>
        <PrivacyPolicyView />
      </Suspense>
    </main>
  );
}
