// 注销自己的账号（契约 closeAccount）：服务端最多等二十来秒（请外部服务作废授权）才回，比平常的 30 秒多给一些，所以自己写请求，类型照契约。
import type { AccountClosing, AccountCloseConfirm } from "./generated/model";
import { apiRequest } from "./request";

const closeMillis = 60_000;

export function closeAccountNow(confirm: AccountCloseConfirm) {
  return apiRequest<AccountClosing>({ url: "/api/v1/me/closing", method: "POST", headers: { "Content-Type": "application/json" }, data: confirm, timeout: closeMillis });
}
