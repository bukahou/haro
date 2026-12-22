"use client";

// 连外框都画不出来时（样式、文字的组件可能都用不了）：只用最基本的元素。
import messages from "../../messages/zh.json";

export default function GlobalError({ reset }: { error: Error; reset: () => void }) {
  return (
    <html lang="zh">
      <body style={{ fontFamily: "system-ui, sans-serif", padding: 24 }}>
        <h1 style={{ fontSize: 20 }}>{messages.crash.title}</h1>
        <p>{messages.crash.body}</p>
        <button type="button" onClick={reset}>
          {messages.crash.retry}
        </button>
      </body>
    </html>
  );
}
