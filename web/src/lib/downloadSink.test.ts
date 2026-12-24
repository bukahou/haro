import assert from "node:assert/strict";
import { after, beforeEach, mock, test } from "node:test";

import { openBrowser } from "../testing/browser.ts";

const browser = await openBrowser();
const { forgetKept, forgetKeptInTime, openSink, SinkCancelled } = await import("./downloadSink.ts");
mock.timers.enable({ apis: ["setTimeout"] }); // 交出去以后过十分钟才清：不等
after(() => browser.close());

// 假的私有空间（OPFS）：和真的一样，写的要 close 才算数，abort 的不留
class FakeFile {
  name: string;
  content = Buffer.alloc(0);
  lastModified = Date.now();
  removed = false;
  kind = "file";
  constructor(name: string) {
    this.name = name;
  }
  async createWritable() {
    let written = Buffer.alloc(0);
    let at = 0;
    return {
      write: async (chunk: Uint8Array) => {
        written = Buffer.concat([written.subarray(0, at), chunk]);
        at = written.length;
      },
      truncate: async (size: number) => void (written = written.subarray(0, size)),
      seek: async (to: number) => void (at = to),
      close: async () => void (this.content = written),
      abort: async () => undefined,
    };
  }
  async getFile() {
    return Object.assign(new Blob([this.content]), { lastModified: this.lastModified });
  }
  async remove() {
    this.removed = true;
  }
}

let files: Map<string, FakeFile>;
let downloads: { name: string; content: Promise<ArrayBuffer> }[];

beforeEach(() => {
  files = new Map();
  downloads = [];
  const root = {
    getFileHandle: async (name: string) => files.get(name) ?? files.set(name, new FakeFile(name)).get(name)!,
    removeEntry: async (name: string) => void files.delete(name),
    entries: async function* () {
      yield* [...files.entries()];
    },
  };
  Object.assign(globalThis, {
    FileSystemFileHandle: FakeFile,
    document: { createElement: () => ({ href: "", download: "", click(this: { href: string; download: string }) { downloads.push({ name: this.download, content: fetch(this.href).then((response) => response.arrayBuffer()) }); } }) },
  });
  Object.defineProperty(globalThis, "navigator", { configurable: true, value: { storage: { getDirectory: async () => root } } });
  delete (window as { showSaveFilePicker?: unknown }).showSaveFilePicker;
});

const bytes = (text: string) => new Uint8Array(Buffer.from(text));
const open = () => openSink("haro-20261224.zip", "application/zip", ".zip");
const saved = async () => Buffer.from(await downloads[0].content).toString();

test("主人选了文件：直接写进去；从头来的盖掉前面的；不要了的，刚建的空文件拿走，本来就有的那份原样留着", async () => {
  const picked = new FakeFile("x.zip");
  const asked: unknown[] = [];
  Object.assign(window, { showSaveFilePicker: async (options: unknown) => (asked.push(options), picked) });
  const sink = await open();
  assert.equal(sink.kind, "disk");
  await sink.write(bytes("旧的"));
  await sink.restart();
  await sink.write(bytes("ab"));
  await sink.write(bytes("cd"));
  assert.equal(picked.content.length, 0); // 没下完之前那个文件里什么都没有
  await sink.finish();
  assert.deepEqual([picked.content.toString(), downloads.length, files.size], ["abcd", 0, 0]);
  assert.deepEqual(asked, [{ suggestedName: "haro-20261224.zip", types: [{ accept: { "application/zip": [".zip"] } }] }]);

  const second = await open(); // 又选了同一个文件，下到一半不要了
  await second.write(bytes("zz"));
  await second.discard();
  assert.deepEqual([picked.content.toString(), picked.removed], ["abcd", false]);
  picked.content = Buffer.alloc(0);
  await (await open()).discard();
  assert.equal(picked.removed, true);
});

test("选的时候点了取消：不下，也不换别的办法；弹不出来的换私有空间", async () => {
  Object.assign(window, { showSaveFilePicker: async () => Promise.reject(new DOMException("x", "AbortError")) });
  await assert.rejects(open(), SinkCancelled);
  assert.equal(files.size, 0);
  Object.assign(window, { showSaveFilePicker: async () => Promise.reject(new DOMException("x", "SecurityError")) });
  assert.equal((await open()).kind, "browser");
});

test("没有选文件的框：先写进私有空间，下完再交给浏览器的下载；不要了的不留", async () => {
  const sink = await open();
  assert.equal(sink.kind, "browser");
  await sink.write(bytes("ab"));
  await sink.write(bytes("cd"));
  await sink.finish();
  assert.deepEqual([downloads[0].name, await saved()], ["haro-20261224.zip", "abcd"]);
  const dropped = await open();
  assert.equal(files.size, 2);
  await dropped.discard();
  assert.equal(files.size, 1);
});

test("清掉留着的：平常只清放够了的（刚交出去的浏览器还在抄），登出、注销时全清；别的文件不动", async () => {
  await (await open()).finish();
  await (await open()).finish();
  files.set("别的", new FakeFile("别的"));
  await forgetKept();
  assert.equal(files.size, 3);
  [...files.values()][0].lastModified = Date.now() - 20 * 60_000;
  mock.timers.tick(11 * 60_000); // 开着这一页等到了时候，自己也清
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(files.size, 2);
  await forgetKept(true);
  assert.deepEqual([...files.keys()], ["别的"]);
});

test("打开一页时清一次，刚下完的到了时候再清；提前离开就不清了", async () => {
  await (await open()).finish();
  mock.timers.reset(); // 下完就把标签页关了：那一次自己不会来清
  mock.timers.enable({ apis: ["setTimeout"] });
  const settled = () => new Promise((resolve) => setImmediate(resolve));
  const [kept] = files.values();
  forgetKeptInTime()();
  await settled();
  kept.lastModified = Date.now() - 20 * 60_000;
  mock.timers.tick(11 * 60_000);
  await settled();
  assert.equal(files.size, 1); // 打开的时候还没到，又提前离开了
  kept.lastModified = Date.now();
  const leave = forgetKeptInTime();
  await settled();
  assert.equal(files.size, 1);
  kept.lastModified = Date.now() - 20 * 60_000;
  mock.timers.tick(11 * 60_000);
  await settled();
  assert.equal(files.size, 0);
  leave();
});

test("两样都没有的旧浏览器：攒成一块一块交出去，内容不差；从头来、不要了都不留", async () => {
  Object.assign(globalThis, { FileSystemFileHandle: undefined });
  const sink = await open();
  assert.equal(sink.kind, "memory");
  await sink.write(bytes("旧的"));
  await sink.restart();
  const big = new Uint8Array(5 << 20).fill(7);
  for (let i = 0; i < 4; i++) await sink.write(big);
  await sink.finish();
  assert.equal((await downloads[0].content).byteLength, 20 << 20);
  await forgetKept(true); // 没有私有空间：什么都不做
});
