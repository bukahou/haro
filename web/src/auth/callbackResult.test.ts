import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";

import { callbackResult } from "./callbackResult.ts";

const address = "https://web.example.com/auth/callback";

test("登录回来：失败的带着服务端给的错误码，登录页照它说明；成功的取出令牌；不是这里发起的不收", () => {
  assert.deepEqual(callbackResult(`${address}?oidc_error=login_expired`, true), { error: "login_expired" });
  assert.deepEqual(callbackResult(`${address}?oidc_error=pending_approval`, false), { error: "pending_approval" });
  assert.deepEqual(callbackResult(`${address}#access_token=a&refresh_token=r`, true), { tokens: { accessToken: "a", refreshToken: "r" } });
  assert.deepEqual(callbackResult(`${address}#access_token=a&refresh_token=r`, false), { error: "not_started_here" });
  assert.deepEqual(callbackResult(address, true), { error: "missing" });
});

test("回调页先取地址再擦掉地址栏：擦掉以后错误码就读不到了", () => {
  const page = readFileSync(new URL("../app/auth/callback/page.tsx", import.meta.url), "utf8");
  assert.ok(page.indexOf("window.location.href") > 0 && page.indexOf("window.location.href") < page.indexOf("replaceState("), "擦掉地址栏以后才读地址");
});
