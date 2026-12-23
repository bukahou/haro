// 点「发送」（契约 sendMail）：等到有结果才回，最多一分钟左右。生成的函数不能单独定等多久（平常 30 秒就算断了），所以这里自己写请求，类型照契约。
// 没收到回答的，照原样再发一次也只会发一封（服务端只换得到一次「正在发」）。
import type { Mail, MailVersion } from "./generated/model";
import { apiRequest } from "./request";

const sendMillis = 75_000; // 要比服务端等的长（契约里写的一分钟左右）

export function sendMail(mailId: string, version: MailVersion) {
  return apiRequest<Mail>({
    url: `/api/v1/mails/${encodeURIComponent(mailId)}/send`,
    method: "POST",
    headers: { "Content-Type": "application/json" },
    data: version,
    timeout: sendMillis,
  });
}
