// 在一条对话里传一份文件（契约 uploadFile）：生成的函数不能报传了多少、不能半路停，所以这里自己写请求，类型照契约。
import type { UploadedFile, UploadFileParams } from "./generated/model";
import { apiRequest } from "./request";

export function uploadConversationFile(conversationId: string, file: File, onProgress: (part: number) => void, signal: AbortSignal) {
  return apiRequest<UploadedFile>({
    url: `/api/v1/conversations/${encodeURIComponent(conversationId)}/files`,
    method: "POST",
    headers: { "Content-Type": "application/octet-stream" }, // 是什么文件由服务端照内容认；浏览器说的类型不准，也不一定是契约里列的几种
    params: { name: file.name } satisfies UploadFileParams,
    data: file,
    signal,
    onUploadProgress: ({ progress }) => onProgress(progress ?? 0),
  });
}
