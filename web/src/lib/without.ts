// 去掉一个键的那一份（store 里按编号记的几张表用）。
export const without = <T,>(record: Record<string, T>, key: string): Record<string, T> => Object.fromEntries(Object.entries(record).filter(([other]) => other !== key));
