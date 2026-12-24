"use client";

// 替主人发的邮件：对话里的卡片、「等你处理」点进来的那一页、「发过的邮件」看的是同一份，最近一次读到的最新一版放在 known。
// 现在怎样、能点什么都是服务端给的。点了没收到回答的（断网），这里自己隔一会儿去看它现在怎样，看清楚之前不给再点；只会发一封由服务端守着。
import { create } from "zustand";

import { deleteMail, discardMail, editMail, getMail, listMails, retryMail } from "@/api/generated/mails/mails";
import type { Mail } from "@/api/generated/model";
import { sendMail } from "@/api/mails";
import { fieldProblemsOf, problemMessage, problemOf } from "@/api/problem";
import { useSession } from "@/auth/session";
import { without } from "@/lib/without";

import { useAccount } from "./account";
import { nextRead, useChanges } from "./changes";
import { alreadySaved, editOf, type MailDraft, type TouchedFields } from "./mailDraft";

export type MailStep = "send" | "edit" | "discard" | "retry" | "remove";

// 点了以后没顺利做完：服务端写明的原因；没收到回答，还不知道做成没有；没收到回答，看过了，没有做成
export type MailTrouble = { kind: "problem"; message: string } | { kind: "unsure"; step: MailStep } | { kind: "notDone"; step: MailStep };

export interface MailRecords {
  waiting: string[] | null; // 等着点发送的；null = 还没读到
  expired: string[]; // 过期了没发的，刚过期的在前
  ids: string[]; // 点过发送的，新的在前
  nextBefore: string | null;
  loadingOlder: boolean;
  error: string | null;
}

interface MailsState {
  known: Record<string, { mail: Mail; read: number }>;
  gone: Record<string, true>; // 不在了（删掉了、过期清掉了）
  errors: Record<string, string>; // 最近一次没读到的说明
  acting: Record<string, MailStep>;
  troubles: Record<string, MailTrouble>;
  drafts: Record<string, MailDraft>; // 正在改的字：换了页面、卡片重画了都还在
  records: MailRecords;
  learn: (mails: Mail[], read: number) => void;
  read: (mailId: string) => Promise<void>;
  recheck: (mailId: string) => void; // 「现在就看看」：不等下一次
  send: (mail: Mail) => Promise<boolean>; // 下面几样都交回做成了没有
  retry: (mail: Mail) => Promise<boolean>;
  discard: (mailId: string) => Promise<boolean>;
  remove: (mailId: string) => Promise<boolean>;
  startEdit: (mail: Mail) => void;
  touch: (mailId: string, fields: TouchedFields) => void;
  rebase: (mailId: string) => void; // 看过别处改的了，照最新的那一版接着改
  dropDraft: (mailId: string) => void;
  save: (mailId: string) => Promise<boolean>;
  open: () => Promise<void>;
  loadOlder: () => Promise<void>;
}

// 没收到回答以后，隔多久看一次（一直读不到就越隔越久，最长半分钟）；看到几次都还没动过才说没做成（刚发出去的那一下可能还在路上）
const recheckMillis = 2000;
const longestRecheckMillis = 30_000;
const untouchedChecks = 2;

const noRecords: MailRecords = { waiting: null, expired: [], ids: [], nextBefore: null, loadingOlder: false, error: null };

export const useMails = create<MailsState>((set, get) => {
  const wakes = new Map<string, () => void>(); // 正在隔一会儿看一次的：叫一声就马上看
  let opened = 0; // 第几次读清单：先发的后到时不要

  const trouble = (mailId: string, found: MailTrouble | null) =>
    set((state) => ({ troubles: found ? { ...state.troubles, [mailId]: found } : without(state.troubles, mailId) }));
  const patchDraft = (mailId: string, change: Partial<MailDraft>) =>
    set((state) => (state.drafts[mailId] ? { drafts: { ...state.drafts, [mailId]: { ...state.drafts[mailId], ...change } } } : {}));
  const forget = (mailId: string) =>
    set((state) => ({ known: without(state.known, mailId), errors: without(state.errors, mailId), gone: { ...state.gone, [mailId]: true } }));

  // look 看它现在怎样；没读到的交回 undefined，不在了的 null
  const look = async (mailId: string): Promise<Mail | null | undefined> => {
    const read = nextRead();
    try {
      get().learn([await getMail(mailId)], read);
      return get().known[mailId].mail;
    } catch (failure) {
      if (problemOf(failure)?.code === "not_found") {
        forget(mailId);
        return null;
      }
      set((state) => ({ errors: { ...state.errors, [mailId]: problemMessage(failure) } }));
      return undefined;
    }
  };

  // follow 在没收到回答以后隔一会儿看一次，直到看清楚：做成了、在别处变了（现在的样子已经说得清），或者一直没动过。看清楚之前不放手，
  // 不然断网久了又能点发送。untouched 判断是不是还和点之前一样。交回做成了没有
  const follow = async (mailId: string, step: MailStep, untouched: (mail: Mail) => boolean): Promise<boolean> => {
    let still = 0;
    trouble(mailId, { kind: "unsure", step });
    for (let wait = recheckMillis; useSession.getState().tokens; ) { // 登出了就不用看了
      const now = await look(mailId);
      if (now === null || (now && !untouched(now))) {
        trouble(mailId, null);
        return true;
      }
      if (now && ++still >= untouchedChecks) break;
      if (now) wait = recheckMillis;
      await new Promise<void>((resolve) => {
        const timer = setTimeout(resolve, wait);
        wakes.set(mailId, () => (clearTimeout(timer), resolve()));
      });
      wakes.delete(mailId);
      wait = Math.min(wait * 1.5, longestRecheckMillis);
    }
    trouble(mailId, { kind: "notDone", step });
    return false;
  };

  // act 做一步：做的时候别的都不能点。服务端说不行的（改过了、过期了……）写出它的说明，再看一遍它现在怎样
  const act = async (mailId: string, step: MailStep, run: () => Promise<Mail | void>, untouched: (mail: Mail) => boolean, refused?: (failure: unknown) => void): Promise<boolean> => {
    if (get().acting[mailId]) return false; // 连点两下
    set((state) => ({ acting: { ...state.acting, [mailId]: step } }));
    trouble(mailId, null);
    let done = false;
    try {
      const mail = await run();
      if (mail) get().learn([mail], nextRead());
      else forget(mailId);
      done = true;
    } catch (failure) {
      const problem = problemOf(failure);
      if (problem && problem.status < 500) {
        if (refused) refused(failure);
        else trouble(mailId, { kind: "problem", message: problemMessage(failure) });
        await look(mailId);
      } else {
        done = await follow(mailId, step, untouched);
      }
    } finally {
      set((state) => ({ acting: without(state.acting, mailId) }));
      useChanges.getState().announce(); // 开着的几处（对话、清单、「等你处理」）重新读
    }
    return done;
  };

  const patchRecords = (change: Partial<MailRecords>) => set((state) => ({ records: { ...state.records, ...change } }));
  const idsOf = (mails: Mail[]) => mails.map((mail) => mail.mail_id);

  return {
    known: {},
    gone: {},
    errors: {},
    acting: {},
    troubles: {},
    drafts: {},
    records: noRecords,

    learn: (mails, read) => {
      const before = get().known;
      set((state) => {
        const known = { ...state.known };
        for (const mail of mails) {
          const held = known[mail.mail_id];
          if (mail.state === "superseded" || (held && (held.read > read || held.mail.version > mail.version))) continue; // 只留最新的那一版；先发的后到时不要
          known[mail.mail_id] = { mail, read };
        }
        return { known, errors: mails.reduce((errors, mail) => without(errors, mail.mail_id), state.errors) };
      });
      if (mails.some(({ mail_id: id }) => before[id]?.mail.state === "waiting" && get().known[id].mail.state !== "waiting")) void useAccount.getState().refresh(); // 发了、不要了、过期了：「等你处理」少一件
    },

    read: async (mailId) => void (await look(mailId)),

    recheck: (mailId) => wakes.get(mailId)?.(), // 正在看的那一下还没回来：不用再看

    send: (mail) => act(mail.mail_id, "send", () => sendMail(mail.mail_id, { version: mail.version }), (now) => now.can_send),
    retry: (mail) => act(mail.mail_id, "retry", () => retryMail(mail.mail_id, { version: mail.version }), (now) => now.can_retry),
    discard: (mailId) => act(mailId, "discard", () => discardMail(mailId), (now) => now.can_discard),
    remove: (mailId) => act(mailId, "remove", () => deleteMail(mailId), () => true),

    startEdit: (mail) => {
      trouble(mail.mail_id, null);
      set((state) => ({ drafts: { ...state.drafts, [mail.mail_id]: state.drafts[mail.mail_id] ?? { base: mail, touched: {}, message: null, problems: {} } } }));
    },
    touch: (mailId, fields) => patchDraft(mailId, { touched: { ...get().drafts[mailId]?.touched, ...fields } }),
    rebase: (mailId) => {
      const latest = get().known[mailId]?.mail;
      if (latest) patchDraft(mailId, { base: latest, message: null, problems: {} });
    },
    dropDraft: (mailId) => set((state) => ({ drafts: without(state.drafts, mailId) })),

    // save 交他改的：出新的一版。别处先改了的（409）不盖掉，他写的留着，两份都给他看（草稿的 base 比最新的旧）
    save: async (mailId) => {
      const draft = get().drafts[mailId];
      const latest = get().known[mailId]?.mail ?? draft?.base;
      if (!draft || latest.version !== draft.base.version) return false;
      const edit = editOf(draft, latest);
      if (!edit) {
        get().dropDraft(mailId); // 没有要改的
        return true;
      }
      patchDraft(mailId, { message: null, problems: {} });
      let answered = false;
      await act(
        mailId,
        "edit",
        async () => {
          const mail = await editMail(mailId, edit);
          answered = true;
          return mail;
        },
        (now) => now.version === edit.version && now.can_edit,
        (failure) => patchDraft(mailId, { message: problemMessage(failure), problems: fieldProblemsOf(failure) }),
      );
      const now = get().known[mailId]?.mail;
      if (!answered && !(now && alreadySaved(edit, now))) return false; // 他写的留着
      get().dropDraft(mailId);
      return true;
    },

    // open 读最新的一页；手上往前翻出来的接得上就留着
    open: async () => {
      const turn = ++opened;
      const read = nextRead();
      try {
        const page = await listMails();
        get().learn([...page.waiting, ...page.expired, ...page.records], read);
        if (turn !== opened) return;
        const newest = idsOf(page.records);
        const held = get().records.ids.filter((id) => !get().gone[id]);
        const joined = held.some((id) => newest.includes(id)); // 接不上（中间隔着没读到的）就只留这一页
        patchRecords({
          waiting: idsOf(page.waiting),
          expired: idsOf(page.expired),
          ids: joined ? [...newest, ...held.filter((id) => !newest.includes(id))] : newest,
          ...(joined ? {} : { nextBefore: page.next_before }),
          error: null,
        });
      } catch (failure) {
        if (turn === opened) patchRecords({ error: problemMessage(failure) });
      }
    },

    loadOlder: async () => {
      const { nextBefore, loadingOlder } = get().records;
      if (nextBefore === null || loadingOlder) return;
      patchRecords({ loadingOlder: true });
      const read = nextRead();
      try {
        const page = await listMails({ before: nextBefore });
        get().learn(page.records, read);
        const { ids, nextBefore: now } = get().records;
        if (now !== nextBefore) return patchRecords({ loadingOlder: false }); // 之间从头读过了，这一页接不上
        patchRecords({ ids: [...ids, ...idsOf(page.records).filter((id) => !ids.includes(id))], nextBefore: page.next_before, loadingOlder: false, error: null });
      } catch (failure) {
        patchRecords({ loadingOlder: false, error: problemMessage(failure) });
      }
    },
  };
});
