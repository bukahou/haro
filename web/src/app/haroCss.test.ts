import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";

// 状态类（.side.open 的 open）和组件类（单独的 .open）重名时，组件的底色、位置会落到带着这个状态的别的部件上：窄屏的侧栏就这样没了底色
test("样式表里的状态类没有单独的一份样式（只定文字颜色的除外）", () => {
  const css = readFileSync(new URL("./haro.css", import.meta.url), "utf8").replace(/\/\*[\s\S]*?\*\//g, "");
  const states = new Set([...css.matchAll(/\.[a-z][\w-]*\.([a-z][\w-]*)/g)].map(([, name]) => name));
  const alone = [...css.matchAll(/(?:^|[,}])\s*\.([a-z][\w-]*)\s*\{([^}]*)\}/gm)].filter(([, , body]) => !/^\s*color: [^;]+;\s*$/.test(body)).map(([, name]) => name);
  assert.ok(states.has("open") && alone.includes("side")); // 真的找到了
  assert.deepEqual(alone.filter((name) => states.has(name)), []);
});
