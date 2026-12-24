import assert from "node:assert/strict";
import { after, test } from "node:test";

import type { ClientConfig, UploadedFile } from "@/api/generated/model";
import type { PickedFile } from "@/stores/files";

import { openBrowser } from "../../testing/browser.ts";

const browser = await openBrowser();
const { createElement } = await import("react");
const { render, wordsOf } = await import("../../testing/render.ts");
const { Composer } = await import("./Composer.tsx");
const { useClientConfig } = await import("../../stores/clientConfig.ts");
const { useFiles } = await import("../../stores/files.ts");
after(() => browser.close());

// 渲染成 HTML 时 zustand 交出的是最初的状态：直接改它
const config = (features: object) => void Object.assign(useClientConfig.getInitialState(), { config: { features, limits: { message_max_files: 3 } } as ClientConfig });
const hold = (...files: Partial<PickedFile>[]) => {
  const known = Object.fromEntries(files.map((file, index) => [`k${index}`, { key: `k${index}`, file: new File([], `${index}.pdf`), part: null, done: false, trouble: null, refused: false, uploaded: null, ...file }]));
  Object.assign(useFiles.getInitialState(), { known, trays: { t: Object.keys(known) } });
};
const uploaded: UploadedFile = { file_id: "f1", name: "合同.pdf", kind: "pdf", size_label: "12 页", pages: 12, preview: null, cost_notes: [{ tier: "daily", label: "大约 5 日元" }, { tier: "hard", label: "大约 40 日元" }], history_note: null };
const composer = (more: object = {}) => render(createElement(Composer, { tray: "t", busy: false, onSend: () => undefined, onStop: () => undefined, tier: "daily", placeholder: "说点什么", ...more }));
const canSend = (page: string) => !/<button[^>]*disabled[^>]*aria-label="发送"/.test(page) && page.includes('aria-label="发送"');

test("选文件的按钮只在服务端收的时候有", () => {
  for (const features of [{}, { files: false }]) {
    config(features);
    assert.ok(!composer().includes("添加文件"));
  }
  config({ files: true });
  assert.match(composer(), /添加文件.*accept="\.pdf,\.txt,\.md,/s);
});

test("文件没传好、没传成的时候不能发：几页还没看到；传好了只发文件也行", () => {
  config({ files: true });
  hold();
  assert.equal(canSend(composer()), false); // 什么都没有
  hold({ uploaded, done: true }, { part: 0.4 });
  assert.equal(canSend(composer()), false);
  assert.match(wordsOf(composer()), /40%.*看得到几页以后才能发/);
  hold({ uploaded, done: true }, { trouble: "这份有 120 页，最多 100 页", refused: true });
  assert.equal(canSend(composer()), false);
  hold({ uploaded, done: true });
  assert.equal(canSend(composer()), true);
  assert.match(wordsOf(composer()), /合同\.pdf 12 页 大约 5 日元/);
});

test("只有这一句看得到的（家里说话的那条发了大的），写在大约多少钱下面；之后也带着的不写", () => {
  hold({ uploaded: { ...uploaded, history_note: "只有这一句看得到它" }, done: true });
  assert.match(wordsOf(composer()), /大约 5 日元 只有这一句看得到它/);
  hold({ uploaded, done: true });
  assert.ok(!wordsOf(composer()).includes("只有这一句"));
});

test("大约多少钱照这一句要用的那一档写：这条对话的，或者只有下一句换的", () => {
  hold({ uploaded, done: true });
  assert.match(wordsOf(composer({ tier: "hard" })), /大约 40 日元/);
  assert.match(wordsOf(composer({ nextTier: "hard" })), /大约 40 日元/);
  assert.match(wordsOf(composer({ tier: "hard", nextTier: "daily" })), /大约 5 日元/);
});
