"use client";

// 「haro 记得的」那一页，从上到下：搬过来的还没了结的、最近新记的、自动记的开关、要他挑的（快放不下了）、五组、每次都带着的占了多少、去掉的。
// 先后、名字、写的字都是服务端给的。
import { ClipboardPaste, Info } from "lucide-react";
import { useTranslations } from "next-intl";
import { useEffect, useRef, useState } from "react";

import type { MemoryAttention, MemoryGroup, MemoryPage, MemoryRecent, MemoryRemoved } from "@/api/generated/model";
import { showToast } from "@/components/overlay";
import { Banner, Bar, Button, Card, Failure, Group, ListRow, Loading, SecTitle, Spinner, Toggle } from "@/components/ui";
import { autoKey, useMemory } from "@/stores/memory";

import { ItemList } from "./ItemList";
import type { GroupName } from "./MemoryForm";
import { MemoryRow } from "./MemoryRow";
import { useMemoryPage } from "./useMemoryPage";
import { WrittenText } from "./WrittenText";

// 最近新记的：打开时还有没看过的就摊开着，都看过了收成一行；摊开着的这一次不自己收起来
function Recent({ recent, groups }: { recent: MemoryRecent; groups: GroupName[] }) {
  const t = useTranslations("memory");
  const [fresh, setFresh] = useState(recent.unseen > 0); // 开着的这一次里有过没看过的
  const [folded, setFolded] = useState<boolean | null>(null); // 他自己收起、打开的
  if (recent.unseen > 0 && !fresh) setFresh(true); // 先摆着上次读到的，重新读到以后才知道有新的
  const open = folded === null ? fresh : !folded;
  if (!recent.items.length) {
    return (
      <Card title={recent.title}>
        <p className="sub">{recent.note}</p>
      </Card>
    );
  }
  return (
    <section>
      <div className="between memory-head">
        <SecTitle>{recent.title}</SecTitle>
        <Button small kind="plain" onClick={() => setFolded(open)}>
          {t(open ? "foldRecent" : "openRecent")}
        </Button>
      </div>
      {open ? (
        <>
          <p className="sub memory-note">{recent.note}</p>
          <Group>
            <ItemList items={recent.items}>{(item) => <MemoryRow key={item.item_id} item={item} groups={groups} quick watchSeen />}</ItemList>
          </Group>
        </>
      ) : (
        <Group>
          <div className="memory-row sub">{recent.unseen > 0 ? t("recentUnseen", { count: recent.unseen }) : t("recentCount", { count: recent.items.length })}</div>
        </Group>
      )}
    </section>
  );
}

function AutoSwitch({ auto }: { auto: MemoryPage["auto"] }) {
  const busy = useMemory((state) => state.acting[autoKey] ?? false);
  const change = async (on: boolean) => {
    const { message } = await useMemory.getState().setAuto(on);
    if (message) showToast(message);
  };
  return (
    <div className="card mt-3">
      <div className="between">
        <span className="b hstack">
          {auto.title}
          {busy && <Spinner />}
        </span>
        <Toggle on={auto.enabled} label={auto.title} disabled={busy} onChange={(on) => void change(on)} />
      </div>
      <p className="sub mt-1.5">{auto.note}</p>
    </div>
  );
}

function Attention({ attention, groups }: { attention: MemoryAttention; groups: GroupName[] }) {
  return (
    <section>
      <SecTitle>{attention.title}</SecTitle>
      <div className="mb-2">
        <Banner>{attention.note}</Banner>
      </div>
      <Group>
        <ItemList items={attention.items}>{(item) => <MemoryRow key={item.item_id} item={item} groups={groups} quick lighter />}</ItemList>
      </Group>
    </section>
  );
}

function TopicGroup({ group, groups }: { group: MemoryGroup; groups: GroupName[] }) {
  const t = useTranslations("memory");
  return (
    <section id={group.key} className="memory-group" tabIndex={-1}>
      <SecTitle>{group.title}</SecTitle>
      <Group>
        {group.texts.map((text) => (
          <WrittenText key={text.field} text={text} />
        ))}
        <ItemList items={group.items}>{(item) => <MemoryRow key={item.item_id} item={item} groups={groups} />}</ItemList>
        {!group.items.length && !group.texts.length && <div className="memory-row sub">{t("groupEmpty")}</div>}
      </Group>
    </section>
  );
}

function Removed({ removed, groups }: { removed: MemoryRemoved; groups: GroupName[] }) {
  const t = useTranslations("memory");
  const [open, setOpen] = useState(false);
  if (!removed.items.length) return null;
  return (
    <section>
      <div className="between memory-head">
        <SecTitle>{removed.title}</SecTitle>
        <Button small kind="plain" onClick={() => setOpen(!open)}>
          {t(open ? "foldRemoved" : "openRemoved", { count: removed.items.length })}
        </Button>
      </div>
      {open && (
        <>
          <p className="sub memory-note">{removed.note}</p>
          <Group>
            {removed.items.map((item) => (
              <MemoryRow key={item.item_id} item={item} groups={groups} />
            ))}
          </Group>
        </>
      )}
    </section>
  );
}

// at：地址里的 #you、#home（从别处点「你写的那一段」过来），或者搜到的那一行说去改哪一段：读到以后翻到那一组
export function MemoryContents({ at }: { at: string | null }) {
  const t = useTranslations("memory");
  const { page, error } = useMemoryPage();
  const arrived = useRef(false);
  useEffect(() => {
    if (!page || arrived.current) return;
    arrived.current = true;
    const group = at ? document.getElementById(at) : null;
    group?.scrollIntoView({ block: "start" });
    group?.focus({ preventScroll: true });
  }, [page, at]);
  if (!page) return error ? <Failure message={error} /> : <Loading lines={5} />;
  const groups = page.groups.map(({ key, title }) => ({ key, title }));
  const usage = page.resident_usage;
  return (
    <>
      {error && (
        <div className="mb-3">
          <Failure message={error} />
        </div>
      )}
      {page.import && (
        <div className="mb-3">
          <Group>
            <ListRow href={`/me/memory/import/${page.import.import_id}`} icon={ClipboardPaste} title={page.import.title} sub={page.import.note} />
          </Group>
        </div>
      )}
      <Recent recent={page.recent} groups={groups} />
      <AutoSwitch auto={page.auto} />
      {page.attention && <Attention attention={page.attention} groups={groups} />}
      {page.groups.map((group) => (
        <TopicGroup key={group.key} group={group} groups={groups} />
      ))}
      <div className="card mt-3">
        <div className="between mb-2">
          <span className="sub">{t("usageTitle")}</span>
          <span className="cap num">{t("chars", { count: usage.used_chars, max: usage.max_chars })}</span>
        </div>
        <Bar ratio={usage.max_chars ? usage.used_chars / usage.max_chars : 0} warn={!!usage.note} />
        {usage.note && (
          <div className="mt-2.5">
            <Banner icon={Info}>{usage.note}</Banner>
          </div>
        )}
      </div>
      <Removed removed={page.removed} groups={groups} />
    </>
  );
}
