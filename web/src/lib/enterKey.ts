// isPlainEnter 判断这次按键是不是「回车确定」：用输入法选字时的回车不算。Safari 在选字的那次回车里 isComposing 已经是 false，
// 只能靠 keyCode 229（输入法在处理）认出来。
import type { KeyboardEvent } from "react";

export const isPlainEnter = (event: KeyboardEvent) =>
  event.key === "Enter" && !event.nativeEvent.isComposing && event.nativeEvent.keyCode !== 229;
