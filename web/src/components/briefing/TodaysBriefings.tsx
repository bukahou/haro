"use client";

// 今天的简报，放在「找你的」最上面：设置里有哪几份就列哪几份，按节列，每行点得开。字都是服务端写好的。
// 已经出了的展开着，还没出的收着（点开是照现在算的）；从主对话里点「打开」来的（opened）只展开那一份。展开看见了就算看过。
// 关着的只写一句、不去取（取一次服务端可能要查一次天气），除非点名要看它。
import { ChevronDown, ChevronRight, Moon, Newspaper, Sunrise, type LucideIcon } from "lucide-react";
import { useFormatter, useTranslations } from "next-intl";
import Link from "next/link";
import { useCallback, useEffect, useId, useRef } from "react";

import type { Briefing, BriefingLine, BriefingSetting } from "@/api/generated/model";
import { openingOf } from "@/components/outreach/target";
import { useSeen } from "@/components/outreach/useSeen";
import { Failure, Group, Ico, Loading, Tag } from "@/components/ui";
import { dateOfKey } from "@/lib/calendarDays";
import { useRereading } from "@/lib/rereading";
import { foldKeyOf, useBriefings } from "@/stores/briefings";
import { useChanges } from "@/stores/changes";
import { useOutreach } from "@/stores/outreach";
import { useOutreachSettings } from "@/stores/outreachSettings";

const editionIcons: Record<string, LucideIcon> = { morning: Sunrise, evening: Moon };

function LineView({ line }: { line: BriefingLine }) {
  const opening = openingOf(line.target);
  if (!opening) return <div className="brief-line">{line.text}</div>;
  return (
    <Link className="brief-line" href={opening.href}>
      <span className="grow">{line.text}</span>
      <ChevronRight size={16} className="mut shrink-0" aria-hidden />
    </Link>
  );
}

function BriefingContent({ briefing, id }: { briefing: Briefing; id: string }) {
  const box = useRef<HTMLDivElement>(null);
  const { outreach_id: outreachId, sections } = briefing;
  const seen = useOutreach((state) => (outreachId !== null && state.known[outreachId]?.outreach.seen) ?? false);
  useSeen(box, outreachId, seen);
  return (
    <div className="brief-body" id={id} ref={box}>
      {sections.map((section, index) => (
        <div key={index}>
          <h3 className="sub">{section.label}</h3>
          <ul>
            {section.lines.map((line, at) => (
              <li key={at}>
                <LineView line={line} />
              </li>
            ))}
          </ul>
          {section.more_note && <p className="cap">{section.more_note}</p>}
        </div>
      ))}
      {!sections.length && briefing.empty_note && <p>{briefing.empty_note}</p>}
    </div>
  );
}

// isRead 说这一份取不取内容：开着的，或者点名要看的
export const isRead = (setting: BriefingSetting, opened: string | null) => setting.enabled || setting.edition === opened;

// opened：地址里点名要看哪一份；null = 没有点名
export function BriefingView({ setting, opened }: { setting: BriefingSetting; opened: string | null }) {
  const t = useTranslations();
  const format = useFormatter();
  const contentId = useId();
  const box = useRef<HTMLElement>(null);
  const wanted = isRead(setting, opened);
  const briefing = useBriefings((state) => (wanted ? state.today[setting.edition] : undefined));
  const failed = useBriefings((state) => setting.edition in state.errors); // 原因写在下面，几份一样的只写一遍
  const chosen = useBriefings((state) => (briefing ? state.unfolded[foldKeyOf(briefing)] : undefined));
  const unseen = useOutreach((state) => !!briefing?.outreach_id && state.known[briefing.outreach_id]?.outreach.seen === false);
  const foldable = !!briefing?.sections.length; // 没有要说的只有一句，不用收
  const unfolded = !foldable || (chosen ?? (opened === null ? briefing.outreach_id !== null : opened === setting.edition));
  const arrived = opened === setting.edition && !!briefing;
  useEffect(() => {
    if (!arrived || !box.current) return;
    box.current.dataset.arrived = ""; // 标出是哪一份
    box.current.scrollIntoView({ block: "nearest" });
    box.current.focus({ preventScroll: true });
  }, [arrived]);
  const head = (
    <>
      <Ico icon={editionIcons[setting.edition] ?? Newspaper} />
      <span className="grow">
        <span className="block">{briefing?.title ?? setting.label}</span>
        <span className="cap num block">
          {[briefing && format.dateTime(dateOfKey(briefing.date), { month: "long", day: "numeric" }), setting.enabled ? t("briefing.daily", { time: setting.time }) : t("briefing.off")].filter(Boolean).join(" · ")}
        </span>
      </span>
    </>
  );
  return (
    <section className="brief" ref={box} tabIndex={-1} aria-label={briefing?.title ?? setting.label}>
      <h2>
        {foldable ? (
          <button type="button" className="row" aria-expanded={unfolded} aria-controls={contentId} onClick={() => useBriefings.getState().fold(briefing, !unfolded)}>
            {head}
            {unseen && !unfolded && <Tag tone="accent">{t("outreach.new")}</Tag>}
            <span className="chev">
              <ChevronDown size={18} className={unfolded ? "rotate-180" : undefined} aria-hidden />
            </span>
          </button>
        ) : (
          <div className="row">{head}</div>
        )}
      </h2>
      {briefing && unfolded && <BriefingContent briefing={briefing} id={contentId} />}
      {wanted && !briefing && !failed && (
        <div className="brief-body" aria-busy="true">
          <div className="sk" style={{ width: "60%" }} />
        </div>
      )}
    </section>
  );
}

// asked 是地址里点名要看哪一份；failure 是这一页别处已经写着的出错说明：同一句不写两遍
export function TodaysBriefings({ asked, failure }: { asked: string | null; failure?: string }) {
  const { settings, error, load } = useOutreachSettings();
  const errors = useBriefings((state) => state.errors);
  const touched = useChanges((changes) => changes.touched); // 日程、要办的在别处改了
  const listed = settings?.briefings ?? []; // 没开简报的、以前的服务端没有
  const opened = listed.some((setting) => setting.edition === asked) ? asked : null; // 不认得的当成没点名
  const editions = listed.filter((setting) => isRead(setting, opened)).map((setting) => setting.edition).join(" ");
  const read = useCallback(() => {
    for (const edition of editions.split(" ").filter(Boolean)) void useBriefings.getState().load(edition);
  }, [editions]);
  useEffect(read, [read, touched]);
  useEffect(() => void load(), [load]);
  useRereading(
    useCallback(() => {
      void load();
      read();
    }, [load, read]),
  );
  useEffect(() => {
    if (opened) useBriefings.setState({ unfolded: {} }); // 点名要看的：以前收起过也展开
  }, [opened]);
  if (!settings) return error ? <Failure message={error === failure ? null : error} /> : <Loading lines={2} />;
  if (!listed.length) return null;
  const troubles = new Set(listed.filter((setting) => isRead(setting, opened)).flatMap((setting) => errors[setting.edition] ?? []));
  return (
    <div className="stack mb-3">
      <Group>
        {listed.map((setting) => (
          <BriefingView key={setting.edition} setting={setting} opened={opened} />
        ))}
      </Group>
      {[...troubles].map((trouble) => (
        <Failure key={trouble} message={trouble === failure ? null : trouble} />
      ))}
    </div>
  );
}
