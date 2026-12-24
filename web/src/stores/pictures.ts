"use client";

// 选好、还没发出去的图片（排队、重试见 uploadTrays.ts）。选了就开始传；发出去以后还没传完的接着传，传好了才说这一句（chat.ts）。
// 新对话的等发出第一句、对话建好再传。
import { uploadPicture } from "@/api/attachments";

import { useClientConfig } from "./clientConfig";
import { createUploadTrays, type Picked } from "./uploadTrays";

export interface Picture extends Picked {
  attachmentId: string | null; // 传好了
}

export const usePictures = createUploadTrays<{ attachmentId: string | null }>({
  unsent: { attachmentId: null },
  upload: async (...upload) => ({ attachmentId: (await uploadPicture(...upload)).attachment_id }),
  limits: () => {
    const limits = useClientConfig.getState().config?.limits;
    return { maxBytes: limits?.attachment_max_bytes, maxCount: limits?.message_max_attachments ?? 1 }; // 以前的服务端没有这一项：一句一张
  },
});

export const picturesOf = (keys: string[]): Picture[] => keys.flatMap((key) => usePictures.getState().known[key] ?? []);
