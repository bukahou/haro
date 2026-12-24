// 正在注销的账号：登录是好的，可是除了注销那一页的接口，别的都回 403 account_closing（契约 0.40.0）。⛔ 不当成令牌失效去刷新、退出：
// 整页去注销那一页（/closing），在那里撤销或者退出登录。整页去是为了把已经读进来的对话、日程清掉。
import { problemOf } from "./problem";

export const closingPath = "/closing";

export function leaveIfClosing(failure: unknown): boolean {
  if (problemOf(failure)?.code !== "account_closing") return false;
  if (window.location.pathname !== closingPath) window.location.replace(closingPath);
  return true;
}
