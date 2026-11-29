// 交一笔的几张图：契约 uploadReceipt 的 multipart（每张一个 images 部分，按顺序）。生成的函数把请求体原样交给 axios，
// axios 收到 FormData 才按 multipart 发（自己带分隔符），所以这里装好 FormData 再交过去。
import { uploadReceipt } from "./generated/expenses/expenses";
import type { UploadReceiptBodyOne, UploadReceiptParams } from "./generated/model";

export function uploadReceiptImages(files: File[], params?: UploadReceiptParams) {
  const form = new FormData();
  for (const file of files) form.append("images", file);
  return uploadReceipt(form as unknown as UploadReceiptBodyOne, params);
}
