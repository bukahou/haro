// 测试用的假浏览器和假服务端：网页的 store、接口代码原样跑在 Node 里（登录存在假的 localStorage，请求真的发到本机的假服务端）。
// 用法：先 openBrowser，再动态 import 要测的模块（"@/…" 和不带后缀的路径由这里的解析钩子认）。
import { existsSync } from "node:fs";
import { createServer, type IncomingMessage, type ServerResponse } from "node:http";
import { registerHooks } from "node:module";
import type { AddressInfo } from "node:net";
import { fileURLToPath, pathToFileURL } from "node:url";

const sourceRoot = fileURLToPath(new URL("../", import.meta.url));

registerHooks({
  resolve(specifier, context, next) {
    const base = specifier.startsWith("@/")
      ? pathToFileURL(sourceRoot + specifier.slice(2)).href
      : specifier.startsWith(".") && context.parentURL?.startsWith("file:")
        ? new URL(specifier, context.parentURL).href
        : null;
    for (const suffix of base ? [".ts", "/index.ts"] : []) {
      if (existsSync(fileURLToPath(base + suffix))) return next(base + suffix, context);
    }
    return next(specifier, context);
  },
});

export type Handler = (request: IncomingMessage, body: string, response: ServerResponse) => void;

export interface FakeBrowser {
  visited: string[]; // 整页跳去了哪里（location.replace）
  stored: Map<string, string>; // localStorage：直接改它 = 别的标签页改了
  storageChanged: (key: string) => void; // 别的标签页改完，浏览器报给这个标签页的 storage 事件
  serve: (handler: Handler) => void; // 换一个假服务端的行为
  close: () => Promise<void>;
}

// openBrowser 建一个假浏览器；一个测试文件里只建一次（store 是模块级的单例）。
export async function openBrowser(): Promise<FakeBrowser> {
  let handler: Handler = (_request, _body, response) => response.writeHead(404).end();
  const server = createServer((request, response) => {
    const chunks: Buffer[] = [];
    request.on("data", (chunk: Buffer) => chunks.push(chunk));
    request.on("end", () => handler(request, Buffer.concat(chunks).toString(), response));
  });
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  process.env.NEXT_PUBLIC_API_URL = `http://127.0.0.1:${(server.address() as AddressInfo).port}`;

  const stored = new Map<string, string>();
  const visited: string[] = [];
  const listeners: ((event: { key: string }) => void)[] = [];
  const localStorage = {
    getItem: (key: string) => stored.get(key) ?? null,
    setItem: (key: string, value: string) => void stored.set(key, value),
    removeItem: (key: string) => void stored.delete(key),
  };
  const window = {
    localStorage,
    navigator: {},
    location: { replace: (address: string) => void visited.push(address) },
    addEventListener: (type: string, listener: (event: { key: string }) => void) => void (type === "storage" && listeners.push(listener)),
  };
  Object.assign(globalThis, { window, localStorage });
  return {
    visited,
    stored,
    storageChanged: (key) => listeners.forEach((listener) => listener({ key })),
    serve: (next) => {
      handler = next;
    },
    close: () => {
      server.closeAllConnections();
      return new Promise((resolve) => server.close(() => resolve()));
    },
  };
}
