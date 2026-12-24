// 大文件边下边存的地方（导出可能有几百 MB，⛔ 不能整份攒在网页的内存里）。浏览器做得到哪一步就用哪一步：
//   disk     直接写进主人选的那个文件（showSaveFilePicker：电脑上的 Chrome、Edge）；
//   browser  先写进浏览器给这个网站的私有空间（OPFS），写完再当成平常的下载交出去（Firefox、手机上的 Chrome、新的 Safari）：要多占一份地方，存好以后清掉；
//   memory   上面两样都没有的旧浏览器：每攒够一块就交给浏览器管（Blob），放不放得进硬盘由它定，太大的可能存不成。
import { saveFile } from "./saveFile";

export type SinkKind = "disk" | "browser" | "memory";

export interface DownloadSink {
  kind: SinkKind;
  write: (chunk: Uint8Array<ArrayBuffer>) => Promise<void>;
  restart: () => Promise<void>; // 前面写的不算了，从头来
  finish: () => Promise<void>;
  discard: () => Promise<void>; // 不要了：不留半份
}

// 主人在选存哪里的时候点了取消
export class SinkCancelled extends Error {}

interface Picker {
  showSaveFilePicker?: (options: { suggestedName: string; types: { accept: Record<string, string[]> }[] }) => Promise<FileSystemFileHandle>;
}
type Removable = FileSystemFileHandle & { remove?: () => Promise<void> };

const keptPrefix = "haro-download-"; // 私有空间里的那几份叫什么（几个标签页同时下时各一份）
const keptMillis = 10 * 60_000; // 交出去以后浏览器还要把它抄到「下载」里：几百 MB 要一阵

const canWrite = () => typeof FileSystemFileHandle !== "undefined" && "createWritable" in FileSystemFileHandle.prototype;

async function writing(handle: FileSystemFileHandle, kind: SinkKind, finish: () => Promise<void>, forget: () => Promise<void>): Promise<DownloadSink> {
  const file = await handle.createWritable();
  return {
    kind,
    write: (chunk) => file.write(chunk),
    restart: async () => {
      await file.truncate(0);
      await file.seek(0);
    },
    finish: async () => {
      await file.close();
      await finish();
    },
    discard: async () => {
      await file.abort().catch(() => undefined);
      await forget().catch(() => undefined);
    },
  };
}

// forgetKept 清掉私有空间里下完了的那几份（里面是主人的全部数据）：每次打开网页清放够了的；登出、注销时全清（all）
export async function forgetKept(all = false): Promise<void> {
  if (!canWrite()) return;
  try {
    const root = await navigator.storage.getDirectory();
    for await (const [name, entry] of root.entries()) {
      if (!name.startsWith(keptPrefix) || entry.kind !== "file") continue;
      const { lastModified } = await (entry as FileSystemFileHandle).getFile();
      if (all || Date.now() - lastModified > keptMillis) await root.removeEntry(name).catch(() => undefined); // 正在写的删不掉，下次再清
    }
  } catch {
    // 无痕窗口里不给用的：本来就没有
  }
}

// forgetKeptInTime 打开一页时清一次、开着到了时候再清一次（刚下完的那时还不能清）；返回离开时要做的。没登录的登录页也要用：登录失效了就没有别的地方清
export function forgetKeptInTime(): () => void {
  void forgetKept();
  const timer = setTimeout(() => void forgetKept(), keptMillis + 1000);
  return () => clearTimeout(timer);
}

function inMemory(name: string, type: string): DownloadSink {
  const block = 8 << 20;
  let blocks: Blob[] = [];
  let held: Uint8Array<ArrayBuffer>[] = [];
  let bytes = 0;
  const hand = () => {
    if (bytes) blocks.push(new Blob(held));
    held = [];
    bytes = 0;
  };
  const drop = async () => {
    blocks = [];
    held = [];
    bytes = 0;
  };
  return {
    kind: "memory",
    write: async (chunk) => {
      held.push(chunk);
      if ((bytes += chunk.length) >= block) hand();
    },
    restart: drop,
    finish: async () => {
      hand();
      saveFile(new Blob(blocks, { type }), name);
      await drop();
    },
    discard: drop,
  };
}

// openSink 定存哪里：⭐ 要在点按钮的那一下里直接调用（选文件的框只有那时才弹得出来），先于发请求。
export async function openSink(name: string, type: string, extension: string): Promise<DownloadSink> {
  const pick = (window as Picker).showSaveFilePicker;
  if (pick) {
    try {
      const handle: Removable = await pick.call(window, { suggestedName: name, types: [{ accept: { [type]: [extension] } }] });
      return await writing(handle, "disk", async () => undefined, async () => {
        if ((await handle.getFile()).size === 0) await handle.remove?.(); // 选的时候刚建的空文件；盖掉已有的那种，原来的内容还在，不动
      });
    } catch (failure) {
      if (failure instanceof DOMException && failure.name === "AbortError") throw new SinkCancelled();
      // 弹不出来、不让写（公司管着的电脑）：换下面的
    }
  }
  if (canWrite()) {
    try {
      const root = await navigator.storage.getDirectory();
      const kept = `${keptPrefix}${crypto.randomUUID()}.zip`;
      const handle = await root.getFileHandle(kept, { create: true });
      return await writing(
        handle,
        "browser",
        async () => {
          saveFile(await handle.getFile(), name);
          setTimeout(() => void forgetKept(), keptMillis + 1000);
        },
        () => root.removeEntry(kept),
      );
    } catch {
      // 无痕窗口里不给用的
    }
  }
  return inMemory(name, type);
}
