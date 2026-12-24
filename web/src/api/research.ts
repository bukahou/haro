// 写一份能发给别人的结论（契约 shareResearch）：第一次要等模型去掉说到主人的地方，服务端最多等一分钟，平常的 30 秒不够。
import type { ResearchShare } from "./generated/model";
import { apiRequest } from "./request";

const shareMillis = 75_000;

export const writeResearchShare = (taskId: number) => apiRequest<ResearchShare>({ url: `/api/v1/research/tasks/${taskId}/share`, method: "POST", timeout: shareMillis });
