// 下载账目表格（契约 exportExpenses）：生成的函数只交回内容，文件名写在响应头里，所以这里自己写请求。
import messages from "../../messages/zh.json";

import type { ExportExpensesParams } from "./generated/model";
import { apiResponse } from "./request";

export interface ExpenseTable {
  name: string;
  content: Blob;
}

// month：哪个月；不给是全部。收到的不是表格（网关的页面之类）时抛错：⛔ 不存成 csv
export async function fetchExpenseTable(month?: string): Promise<ExpenseTable> {
  const { data, headers } = await apiResponse<Blob>({ url: "/api/v1/expenses/export", method: "GET", params: { month } satisfies ExportExpensesParams, responseType: "blob" });
  if (!data.type.startsWith("text/csv")) throw new Error(messages.expenses.export.notTable);
  const named = /filename="([^"]+)"/.exec(String(headers["content-disposition"] ?? ""));
  return { name: named?.[1] ?? "expenses.csv", content: data };
}
