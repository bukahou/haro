// 测试里等一件事成立：隔几毫秒看一次，太久了就失败、说出等的是什么。不要等固定的毫秒数：机器忙的时候一次请求可能要几百毫秒。
import assert from "node:assert/strict";

const pollMillis = 5;
const longestMillis = 5_000;

export async function until(what: string, done: () => boolean): Promise<void> {
  for (const deadline = Date.now() + longestMillis; !done(); ) {
    assert.ok(Date.now() < deadline, `一直没等到：${what}`);
    await new Promise((resolve) => setTimeout(resolve, pollMillis));
  }
}
