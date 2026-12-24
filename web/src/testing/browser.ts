// 测试用的假浏览器和假服务端：网页的 store、接口代码原样跑在 Node 里（登录存在假的 localStorage，请求真的发到本机的假服务端）。
// 用法：先 openBrowser，再动态 import 要测的模块（"@/…" 和不带后缀的路径由这里的解析钩子认；画面的 .tsx 用 typescript 转成 JS，
// 配 render.ts 渲染成 HTML 看写了什么）。
import { existsSync, readFileSync } from "node:fs";
import { createServer, type IncomingMessage, type ServerResponse } from "node:http";
import { createRequire, registerHooks } from "node:module";
import type { AddressInfo } from "node:net";
import { fileURLToPath, pathToFileURL } from "node:url";

import ts from "typescript";

const sourceRoot = fileURLToPath(new URL("../", import.meta.url));

// 从 ES 模块里引用的 CommonJS 包（react、next）包一层：钩子开着时 Node 22 自己转会出错
function importedPackage(address: string): string {
  const path = fileURLToPath(address);
  const names = Object.keys(createRequire(address)(path) as object).filter((name) => name !== "default" && /^[A-Za-z_$][\w$]*$/.test(name));
  return `import { createRequire } from "node:module"; const found = createRequire(import.meta.url)(${JSON.stringify(path)});
    export default found; export const { ${names.join(", ")} } = found;`;
}

registerHooks({
  resolve(specifier, context, next) {
    const base = specifier.startsWith("@/")
      ? pathToFileURL(sourceRoot + specifier.slice(2)).href
      : specifier.startsWith(".") && context.parentURL?.startsWith("file:")
        ? new URL(specifier, context.parentURL).href
        : null;
    for (const suffix of base ? [".ts", ".tsx", "/index.ts"] : []) {
      if (existsSync(fileURLToPath(base + suffix))) return next(base + suffix, context);
    }
    return next(/^next\/[a-z]+$/.test(specifier) ? `${specifier}.js` : specifier, context); // next/link 这类：打包工具认，Node 要写后缀
  },
  load(address, context, next) {
    if (address.includes("/node_modules/")) {
      const loaded = next(address, context);
      return loaded.format === "commonjs" && context.conditions.includes("import") ? { format: "module", source: importedPackage(address), shortCircuit: true } : loaded;
    }
    if (!address.startsWith("file:")) return next(address, context);
    if (address.endsWith(".json")) return { format: "module", source: `export default ${readFileSync(fileURLToPath(address), "utf8")}`, shortCircuit: true };
    if (!address.endsWith(".tsx")) return next(address, context);
    const compilerOptions = { jsx: ts.JsxEmit.ReactJSX, module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2022 };
    return { format: "module", source: ts.transpileModule(readFileSync(fileURLToPath(address), "utf8"), { compilerOptions }).outputText, shortCircuit: true };
  },
});

export type Handler = (request: IncomingMessage, body: string, response: ServerResponse) => void;

export interface FakeBrowser {
  visited: string[]; // 整页跳去了哪里（location.replace）
  stored: Map<string, string>; // localStorage：直接改它 = 别的标签页改了
  storageChanged: (key: string) => void; // 别的标签页改完，浏览器报给这个标签页的 storage 事件
  serve: (handler: Handler) => void; // 换一个假服务端的行为
  leave: () => boolean; // 刷新、关掉这一页：浏览器会不会先问一句（beforeunload）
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
  const events = new EventTarget();
  const storageOf = (kept: Map<string, string>) => ({
    getItem: (key: string) => kept.get(key) ?? null,
    setItem: (key: string, value: string) => void kept.set(key, value),
    removeItem: (key: string) => void kept.delete(key),
  });
  const localStorage = storageOf(stored);
  const sessionStorage = storageOf(new Map());
  const window = {
    localStorage,
    navigator: {},
    location: { pathname: "/", replace: (address: string) => void visited.push(address) },
    addEventListener: events.addEventListener.bind(events),
    removeEventListener: events.removeEventListener.bind(events),
  };
  Object.assign(globalThis, { window, localStorage, sessionStorage });
  return {
    visited,
    stored,
    storageChanged: (key) => void events.dispatchEvent(Object.assign(new Event("storage"), { key })),
    leave: () => !events.dispatchEvent(new Event("beforeunload", { cancelable: true })),
    serve: (next) => {
      handler = next;
    },
    close: () => {
      server.closeAllConnections();
      return new Promise((resolve) => server.close(() => resolve()));
    },
  };
}
