// 在一条对话里传一张图（契约 uploadAttachment）。生成的函数不能报传了多少、不能半路停，所以这里自己写请求，类型照契约。
import type { AttachmentInfo } from "./generated/model";
import { apiRequest } from "./request";

export function uploadPicture(conversationId: string, file: File, onProgress: (part: number) => void, signal: AbortSignal) {
  return apiRequest<AttachmentInfo>({
    url: `/api/v1/conversations/${encodeURIComponent(conversationId)}/attachments`,
    method: "POST",
    headers: { "Content-Type": file.type || "image/jpeg" }, // 是什么图由服务端照内容认，这里只是说一声
    data: file,
    signal,
    onUploadProgress: ({ progress }) => onProgress(progress ?? 0),
  });
}
