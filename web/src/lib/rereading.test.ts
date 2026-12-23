import assert from "node:assert/strict";
import { mock, test } from "node:test";

import { keepRereading } from "./rereading.ts";

test("停在这一页：每分钟读一次，回到这个窗口马上读一次；看不见时不读，走了就停", () => {
  mock.timers.enable({ apis: ["setInterval", "Date"], now: 1_800_000_000_000 });
  const page = Object.assign(new EventTarget(), { visibilityState: "visible" });
  const window = new EventTarget();
  Object.assign(globalThis, { document: page, window });
  let reads = 0;
  const stop = keepRereading(() => reads++);
  assert.equal(reads, 0); // 打开时读一次由那一页自己管
  mock.timers.tick(60_000);
  mock.timers.tick(60_000);
  assert.equal(reads, 2);
  page.visibilityState = "hidden";
  page.dispatchEvent(new Event("visibilitychange"));
  mock.timers.tick(600_000);
  assert.equal(reads, 2);
  const comeBack = () => {
    page.dispatchEvent(new Event("visibilitychange"));
    window.dispatchEvent(new Event("focus"));
  };
  page.visibilityState = "visible";
  comeBack();
  assert.equal(reads, 3);
  mock.timers.tick(5000);
  window.dispatchEvent(new Event("focus")); // 只是切到别的窗口又回来，一直看得见
  assert.equal(reads, 4);
  stop();
  mock.timers.tick(60_000);
  comeBack();
  assert.equal(reads, 4);
});
