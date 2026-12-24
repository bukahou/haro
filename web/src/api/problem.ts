// 服务端的错误是 RFC 9457 的 problem：detail 是按界面语言写好的说明，title 是 HTTP 的状态名（英文），code 是稳定的错误码。
// 给人看 detail（没有时才用 title），程序要判断时看 code。
import { AxiosError } from "axios";

import messages from "../../messages/zh.json";

import type { Problem } from "./generated/model";

// ProblemError 是不经 axios 的请求（事件流）拿到的 problem。
export class ProblemError extends Error {
  readonly problem: Problem;
  constructor(problem: Problem) {
    super(problem.detail ?? problem.title);
    this.problem = problem;
  }
}

// explainedProblem 从 fetch 的回答里读出 problem；不是 problem 的（网关回的页面之类）是 null，这时用 statusProblem（只有状态码可写）
export async function explainedProblem(response: Response): Promise<ProblemError | null> {
  try {
    return new ProblemError((await response.json()) as Problem);
  } catch {
    return null;
  }
}

export const statusProblem = (response: Response) =>
  new ProblemError({ type: "about:blank", code: "internal", title: response.statusText || String(response.status), status: response.status });

export function problemOf(error: unknown): Problem | null {
  if (error instanceof ProblemError) {
    return error.problem;
  }
  if (error instanceof AxiosError && error.response?.data && typeof error.response.data === "object" && "code" in error.response.data) {
    return error.response.data as Problem;
  }
  return null;
}

// problemMessage 是给人看的一句：服务端给的说明；没收到回答（断网、超时）时写明（axios 自己的说明是英文）；别的用错误本身的说明。
export function problemMessage(error: unknown): string {
  const problem = problemOf(error);
  if (problem) {
    return problem.detail ?? problem.title;
  }
  if (error instanceof AxiosError && !error.response) {
    return messages.common.noAnswer;
  }
  return error instanceof Error ? error.message : String(error);
}

// onlyFieldMessage 是只有一个框的地方（填这次多少、每月总额）写的说明：哪一项不对就在框下面，不用再说是哪一项
export function onlyFieldMessage(message: string, problems: FieldProblems): string {
  const details = [...new Set(Object.values(problems))];
  return details.length ? details.join("；") : message;
}

// FieldProblems 是「哪一项不对」：请求体里的位置（JSON Pointer，例如 /end、/items/0/name）或查询参数名 → 那一项的说明。
// 表单把说明显示在对应的输入框下面；没有 errors 的出错（整体的）是空的。
export type FieldProblems = Record<string, string>;

export function fieldProblemsOf(error: unknown): FieldProblems {
  const fields: FieldProblems = {};
  for (const item of problemOf(error)?.errors ?? []) {
    if (item.parameter) {
      fields[item.parameter] = item.detail;
    } else if (item.pointer) {
      // URI 片段写法（#/items/0/name，按 URI 转义过）→ JSON Pointer；再按 RFC 6901 还原每一段里的 ~1、~0
      const pointer = decodeURIComponent(item.pointer.replace(/^#/, ""));
      fields[pointer.split("/").map((token) => token.replaceAll("~1", "/").replaceAll("~0", "~")).join("/")] = item.detail;
    }
  }
  return fields;
}
