"use client";

// 一封邮件现在的样子：卡片、那一页看的是同一份。given 是跟着对话、清单一起给的那份，已经被新的一版代替的照它自己的显示。
import { useEffect } from "react";

import type { Mail } from "@/api/generated/model";
import { useChanges } from "@/stores/changes";
import { useMails } from "@/stores/mails";

const sendingEveryMillis = 1500;
// 到点以后隔多久再读：这台设备的钟和服务端的差一点，早读了还是没过期
const expirySlackMillis = 1000;

export function useMail(given: Mail): Mail {
  const held = useMails((state) => state.known[given.mail_id]?.mail);
  const mail = given.state === "superseded" || !held || held.version < given.version ? given : held;
  const busy = useMails((state) => state.acting[given.mail_id] !== undefined);
  const { mail_id: id, state, expires_at: expiresAt } = mail;

  // 别处点了发送的（另一个窗口、手机）：正在发时隔一会儿看一次，发完了别的页也跟着变
  const elsewhere = state === "sending" && !busy;
  useEffect(() => {
    if (!elsewhere) return;
    const timer = setInterval(() => {
      if (document.visibilityState !== "visible") return;
      void useMails.getState().read(id).then(() => {
        if (useMails.getState().known[id]?.mail.state !== "sending") useChanges.getState().announce();
      });
    }, sendingEveryMillis);
    return () => clearInterval(timer);
  }, [elsewhere, id]);

  // 到点就作废：那时重新读一次
  useEffect(() => {
    if (!expiresAt) return;
    const timer = setTimeout(
      () => void useMails.getState().read(id).then(() => useChanges.getState().announce()),
      Math.min(Math.max(Date.parse(expiresAt) - Date.now(), 0) + expirySlackMillis, longestTimerMillis),
    );
    return () => clearTimeout(timer);
  }, [expiresAt, id]);
  return mail;
}

const longestTimerMillis = 24 * 60 * 60 * 1000; // 后台准备的有七天；页面开不了那么久，浏览器的定时也只到二十几天
