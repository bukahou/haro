// 对话里的图片：要带令牌取（/attachments/{id}）。同一张只取一次（这一页开着期间）；取图的函数每张一个、一直是同一个，组件据此知道是不是同一张。
import { getAttachment } from "@/api/generated/conversations/conversations";

const loaders = new Map<string, () => Promise<Blob>>();

export function attachmentLoader(attachmentId: string): () => Promise<Blob> {
  let loader = loaders.get(attachmentId);
  if (!loader) {
    let held: Promise<Blob> | null = null;
    loader = () => {
      held ??= getAttachment(attachmentId).catch((failure: unknown) => {
        held = null; // 取失败的下次再试
        throw failure;
      });
      return held;
    };
    loaders.set(attachmentId, loader);
  }
  return loader;
}
