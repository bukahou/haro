// 下载导出全部数据的那一份（契约 getDataExportFile）：带着登录，边下边存（lib/downloadSink.ts），断了照服务端给的 ETag 从断的地方接着下。
// 收到的不是压缩包（没登录、没有了、网关的页面）时抛出说明，⛔ 不当成 zip 存。
import messages from "../../messages/zh.json";

import { useSession } from "@/auth/session";
import type { DownloadSink } from "@/lib/downloadSink";

import { leaveIfClosing } from "./closing";
import { apiBaseURL } from "./config";
import { explainedProblem, statusProblem } from "./problem";
import { interfaceLanguage, refreshTokens } from "./request";

export const exportFilePath = "/api/v1/me/export/file";

// DownloadBroken：路上断了，试了几次都没接上；存了的还在，能接着下
export class DownloadBroken extends Error {}

const retryWaits = [1000, 2000, 4000, 8000, 15_000, 15_000]; // 连着断几次、一点都没下到才算没接上

export interface DownloadProgress {
  received: number;
  total: number;
  waiting: boolean; // 断了，正等着再连
}

async function ask(headers: Record<string, string>, signal: AbortSignal): Promise<Response> {
  const send = (accessToken: string | undefined) =>
    fetch(`${apiBaseURL}${exportFilePath}`, { headers: { ...headers, "Accept-Language": interfaceLanguage, ...(accessToken && { Authorization: `Bearer ${accessToken}` }) }, signal, cache: "no-store" });
  const login = useSession.getState();
  const response = await send(login.tokens?.accessToken);
  if (response.status !== 401 || !login.tokens) return response;
  const renewed = await refreshTokens(login);
  return renewed ? send(renewed.accessToken) : response;
}

// 206 说的是从哪里起、一共多大（bytes 100-999/1000）
function rangeOf(header: string | null): { from: number; total: number } | null {
  const range = /^bytes (\d+)-\d+\/(\d+)$/.exec(header ?? "");
  return range && { from: Number(range[1]), total: Number(range[2]) };
}

// ExportDownload 是下载的一次：run 下到完；抛 DownloadBroken 以后还能再 run，从断的地方接着。别的错存了的已经丢掉。
export class ExportDownload {
  private readonly sink: DownloadSink;
  private readonly onProgress: (progress: DownloadProgress) => void;
  private readonly waits: number[];
  private received = 0;
  private total: number;
  private version: string | null = null;
  private reportedAt = 0;

  constructor(sink: DownloadSink, expected: number, onProgress: (progress: DownloadProgress) => void, waits: number[] = retryWaits) {
    this.sink = sink;
    this.total = expected;
    this.onProgress = onProgress;
    this.waits = waits;
  }

  // 每收一小块就画一次的话，几百 MB 要画上万次
  private report(waiting = false) {
    const now = Date.now();
    if (!waiting && this.received > 0 && this.received < this.total && now - this.reportedAt < 200) return;
    this.reportedAt = now;
    this.onProgress({ received: this.received, total: this.total, waiting });
  }

  async run(signal: AbortSignal): Promise<void> {
    try {
      for (let failures = 0; ; ) {
        const before = this.received;
        if (await this.once(signal)) break;
        failures = this.received > before ? 1 : failures + 1;
        if (failures > this.waits.length) throw new DownloadBroken();
        this.report(true);
        await new Promise((resolve) => setTimeout(resolve, this.waits[failures - 1]));
        signal.throwIfAborted();
      }
      await this.sink.finish();
    } catch (failure) {
      if (!(failure instanceof DownloadBroken)) await this.sink.discard();
      throw failure;
    }
  }

  // once 请求一次、读到断或者读完；返回下完了没有
  private async once(signal: AbortSignal): Promise<boolean> {
    let response: Response;
    try {
      response = await ask(this.received && this.version ? { Range: `bytes=${this.received}-`, "If-Range": this.version } : {}, signal);
    } catch {
      signal.throwIfAborted();
      return false; // 连不上
    }
    if (response.status === 502 || response.status === 503 || response.status === 504) return false; // 正在重启、网关没等到
    if (!response.ok || !response.body) {
      const problem = (await explainedProblem(response)) ?? statusProblem(response);
      leaveIfClosing(problem);
      throw problem;
    }
    if (!response.headers.get("Content-Type")?.startsWith("application/zip")) throw new Error(messages.export.notZip);
    const range = response.status === 206 ? rangeOf(response.headers.get("Content-Range")) : null;
    if (range ? range.from !== this.received : this.received > 0) { // 换了一份、对方从头给：前面存的不算
      if (range) throw new Error(messages.export.notZip);
      await this.sink.restart();
      this.received = 0;
    }
    this.version = response.headers.get("ETag");
    this.total = range?.total ?? (Number(response.headers.get("Content-Length")) || this.total);
    this.report();
    const reader = response.body.getReader();
    for (;;) {
      let chunk: ReadableStreamReadResult<Uint8Array<ArrayBuffer>>;
      try {
        chunk = await reader.read();
      } catch {
        signal.throwIfAborted();
        return false; // 断在半路
      }
      if (chunk.done) return this.received >= this.total; // 没到该有的大小就结束的，也是断了
      await this.sink.write(chunk.value);
      this.received += chunk.value.length;
      this.report();
    }
  }
}
