"use client";

// 搬过来时粘贴的那一段：只留在这个标签页的内存里（不写进浏览器的存储），整理好了就清掉；没整理成、取消了的不用再粘贴一次。
import { create } from "zustand";

export const usePasted = create<{ text: string; set: (text: string) => void }>((set) => ({ text: "", set: (text) => set({ text }) }));
