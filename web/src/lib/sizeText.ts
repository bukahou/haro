// 给人看的大小，和服务端写的一样：KB、MB、GB
export function sizeText(bytes: number): string {
  const mega = bytes / (1 << 20);
  if (mega >= 1024) return `${(mega / 1024).toFixed(1)} GB`;
  if (mega >= 0.95) return `${mega.toFixed(1)} MB`;
  return `${Math.max(bytes > 0 ? 1 : 0, Math.floor(bytes / 1024))} KB`;
}
