// 能盯的几种的图标、要主人先弄好的去哪一页。种类、名字、现在盯不盯得了都是服务端给的（WatchKindOption）。
import { CloudSun, Eye, Globe, Mail, Newspaper, type LucideIcon } from "lucide-react";

const kindIcons: Record<string, LucideIcon> = { page: Globe, topic: Newspaper, weather: CloudSun, mail: Mail };
export const iconOfKind = (kind: string): LucideIcon => kindIcons[kind] ?? Eye; // 以后会加：没见过的用一般的

// 这个网页会填的几种；以后加的不列，免得点了没有东西可填
export const formKinds = ["page", "topic", "weather", "mail"];

// 盯的是不是「来了新的」：话题、来信的变化说的就是最新那一条，和现在的值是一回事，不另写一行
export const isArrival = (kind: string) => kind === "topic" || kind === "mail";
export const changeOf = (kind: string, label: string | null) => (isArrival(kind) ? null : label);

// 在哪一页弄（契约 WatchFixScreen）；不认识的不给按钮
const fixPages = { connectors: "/me/connectors", terminals: "/me/terminals", home: "/me/home" } as const;
export type FixScreen = keyof typeof fixPages;
export const fixPageOf = (screen: string | null | undefined) => (screen && screen in fixPages ? { screen: screen as FixScreen, href: fixPages[screen as FixScreen] } : null);
