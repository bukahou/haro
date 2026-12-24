"use client";

// 选好、还没发出去的文件（PDF、txt、md、csv；排队、重试见 uploadTrays.ts）。选了马上传：传好了服务端才说得出几页、大约多少钱，点发送之前要看得到。
import { uploadConversationFile } from "@/api/files";
import type { UploadedFile } from "@/api/generated/model";
import { useSession } from "@/auth/session";

import { useClientConfig } from "./clientConfig";
import { createUploadTrays, type Picked } from "./uploadTrays";

export interface PickedFile extends Picked {
  uploaded: UploadedFile | null; // 传好了
}

export const useFiles = createUploadTrays<{ uploaded: UploadedFile | null }>({
  unsent: { uploaded: null },
  upload: async (...upload) => ({ uploaded: await uploadConversationFile(...upload) }),
  limits: () => {
    const limits = useClientConfig.getState().config?.limits;
    return { maxBytes: limits?.file_max_bytes, maxCount: limits?.message_max_files ?? 0 };
  },
});

export const filesOf = (keys: string[]): PickedFile[] => keys.flatMap((key) => useFiles.getState().known[key] ?? []);

// 收不收文件（服务端的开关）
export const useTakesFiles = () => useClientConfig((state) => state.config?.features?.files === true);

// 选好的文件只在内存里，刷新、关掉这一页就没了：还有没发出去的时候，浏览器先问一句。换了人登录要整页重来的不问
let owner: string | null = null;
const askBeforeLeaving = (event: BeforeUnloadEvent) => {
  if (useSession.getState().loginId === owner) event.preventDefault();
};
if (typeof window !== "undefined") {
  let asking = false;
  useFiles.subscribe(({ trays }) => {
    const held = Object.values(trays).some((keys) => keys.length > 0);
    if (held === asking) return;
    asking = held;
    owner = useSession.getState().loginId;
    window[held ? "addEventListener" : "removeEventListener"]("beforeunload", askBeforeLeaving as EventListener);
  });
}
