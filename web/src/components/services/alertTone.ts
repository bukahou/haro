// 服务说的事：轻重、恢复了没有用什么颜色；没见过的值照平常的画（字由服务端写好）
import type { ServiceAlert } from "@/api/generated/model";
import type { TagTone } from "@/components/ui";

export const isOpen = (alert: ServiceAlert) => alert.state === "open";
export const severityTone = (alert: ServiceAlert): TagTone => (alert.severity === "critical" ? "danger" : "neutral");
export const stateTone = (alert: ServiceAlert): TagTone => (isOpen(alert) ? "warn" : "accent");
