import assert from "node:assert/strict";
import { after, beforeEach, test } from "node:test";

import type { DataExport } from "../api/generated/model";
import { openBrowser } from "../testing/browser.ts";

const browser = await openBrowser();
const { useSession } = await import("../auth/session.ts");
const { useExportDownload } = await import("./exportDownload.ts");
const { render, wordsOf } = await import("../testing/render.ts");
const { createElement } = await import("react");
const { DownloadView } = await import("../components/account/DownloadExport.tsx");
after(() => browser.close());

const content = Buffer.alloc(3 << 20, 5);
const ready: DataExport = { export_id: "e1", state: "ready", label: "做好了，3.0 MB", note: null, created_at: "2026-12-24T03:00:00Z", expires_at: "2026-12-25T03:00:00Z", bytes: content.length, refresh_after_seconds: null };
const shown = (made = ready) => wordsOf(render(createElement(DownloadView, { ready: made, download: useExportDownload.getState() })));

let disk: { content: Buffer<ArrayBuffer>; full: boolean };

beforeEach(() => {
  useExportDownload.getState().cancel();
  useSession.getState().signIn({ accessToken: "a", refreshToken: "r" });
  disk = { content: Buffer.alloc(0), full: false };
  const handle = {
    createWritable: async () => ({
      write: async (chunk: Uint8Array) => {
        if (disk.full) throw new DOMException("The quota has been exceeded.", "QuotaExceededError");
        disk.content = Buffer.concat([disk.content, chunk]);
      },
      close: async () => undefined,
      abort: async () => undefined,
      truncate: async () => undefined,
      seek: async () => undefined,
    }),
    getFile: async () => new Blob([disk.content]),
  };
  Object.assign(window, { showSaveFilePicker: async () => handle });
  browser.serve((_request, _body, response) => void response.writeHead(200, { "Content-Type": "application/zip", ETag: '"e1"', "Content-Length": content.length }).end(content));
});

test("下载：写着下完了、存在哪；下完以后离开不再问", async () => {
  assert.equal(shown(), "下载");
  const running = useExportDownload.getState().start(ready);
  await new Promise((resolve) => setTimeout(resolve, 5));
  assert.equal(browser.leave(), true); // 正在下：浏览器先问一句
  await running;
  assert.equal(disk.content.length, content.length);
  assert.match(shown(), /存好了，在你刚才选的地方.*再下载一次/);
  assert.equal(browser.leave(), false);
});

test("选存哪里时点了取消：和没点过一样", async () => {
  Object.assign(window, { showSaveFilePicker: async () => Promise.reject(new DOMException("The user aborted a request.", "AbortError")) });
  await useExportDownload.getState().start(ready);
  assert.equal(shown(), "下载");
});

test("存的地方不够：写成中文，能再来一次", async () => {
  disk.full = true;
  await useExportDownload.getState().start(ready);
  assert.match(shown(), /没下载成：这台设备上的地方不够了.*再下载一次/);
});

test("断了没接上：写着下了多少，能接着下、能不下了；换了一份的不显示上一份的", async () => {
  useExportDownload.setState({ phase: "broken", exportId: "e1", progress: { received: 1 << 20, total: 4 << 20, waiting: true }, kind: "memory", error: null });
  assert.match(shown(), /连接断了，没接上。 1\.0 MB \/ 4\.0 MB（25%） 接着下 不下了 .*别关掉这个标签页。 这个浏览器要先整份放在内存里/);
  assert.equal(browser.leave(), true);
  assert.equal(shown({ ...ready, export_id: "e2" }), "下载");
  useSession.getState().signOut(); // 登出要整页重来：不问
  assert.equal(browser.leave(), false);
});
