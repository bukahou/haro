// 别处给的网址（来源、出处）：解析得了、是 http / https 的才做成链接；别的不给点
export function webLink(address: string | null | undefined): { href: string; host: string } | null {
  try {
    const url = new URL(address ?? "");
    return url.protocol === "https:" || url.protocol === "http:" ? { href: url.href, host: url.host } : null;
  } catch {
    return null;
  }
}
