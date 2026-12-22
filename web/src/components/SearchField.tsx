"use client";

// 搜索框：回车时（输入法还在选字时不算）交出去掉首尾空白的问句；空的不交。对话、记忆、账目的搜索共用。
import { Search } from "lucide-react";
import { useState } from "react";

import { isPlainEnter } from "@/lib/enterKey";

export function SearchField({ initial = "", placeholder, onSearch }: { initial?: string; placeholder: string; onSearch: (q: string) => void }) {
  const [input, setInput] = useState(initial);
  return (
    <label className="search mx-0 mb-4" style={{ background: "var(--card)" }}>
      <Search size={18} aria-hidden />
      <input
        type="search"
        placeholder={placeholder}
        aria-label={placeholder}
        value={input}
        onChange={(event) => {
          setInput(event.target.value);
          if (!event.target.value.trim()) onSearch(""); // 清空了：回到不搜的样子
        }}
        onKeyDown={(event) => {
          if (isPlainEnter(event) && input.trim()) onSearch(input.trim());
        }}
      />
    </label>
  );
}
