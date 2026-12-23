// 主人打的金额换成接口要的十进制写法：全角的数字、千分位的逗号、前后的空格都认；是不是个数由服务端说
export const plainAmount = (text: string) => text.normalize("NFKC").replace(/[,\s]/g, "");
