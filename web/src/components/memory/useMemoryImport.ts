"use client";

// 搬过来的一份：正在整理时隔一会儿看一次，整理好了、存了、别处改了都跟着变。改草稿的每一次都交回整份，先后按版本认。
import { useCallback, useEffect, useRef, useState } from "react";

import { discardMemoryImport, getMemoryImport, saveMemoryImport, updateMemoryDraftItem } from "@/api/generated/memory/memory";
import type { MemoryDraftItemUpdate, MemoryImport } from "@/api/generated/model";
import { fieldProblemsOf, problemMessage, problemOf, type FieldProblems } from "@/api/problem";
import { useRereading } from "@/lib/rereading";
import { without } from "@/lib/without";
import { useChanges } from "@/stores/changes";

const sortingEveryMillis = 1200;

const steps: Record<string, number> = { sorting: 0, ready: 1, failed: 1, saved: 2 };

// newer 判断读到的是不是比手上的新：先发的后到时不能盖回去
export const newer = (held: MemoryImport | null, read: MemoryImport): boolean =>
  !held || (steps[read.state] ?? 1) > (steps[held.state] ?? 1) || (read.state === held.state && read.revision >= held.revision);

export type Trouble = { message: string; problems: FieldProblems };

export function useMemoryImport(importId: string) {
  const [view, setView] = useState<MemoryImport | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [gone, setGone] = useState(false);
  const [choosing, setChoosing] = useState<Record<string, string>>({}); // 刚点的、还没有回答的选择
  const [saving, setSaving] = useState(false);
  const leaving = useRef(false); // 自己点了不要了：之后读不到不算意外
  const take = useCallback((read: MemoryImport) => {
    setView((held) => (newer(held, read) ? read : held));
    setError(null);
  }, []);
  const read = useCallback(
    () =>
      getMemoryImport(importId).then(take, (failure: unknown) => {
        if (problemOf(failure)?.code === "not_found") setGone(!leaving.current);
        else setError(problemMessage(failure));
      }),
    [importId, take],
  );
  const reread = useCallback(() => void read(), [read]);
  useEffect(() => void read(), [read]);
  useRereading(reread);
  const sorting = view?.state === "sorting" && !gone;
  useEffect(() => {
    if (!sorting) return;
    const timer = setInterval(() => document.visibilityState === "visible" && reread(), sortingEveryMillis);
    return () => clearInterval(timer);
  }, [sorting, reread]);

  const edit = async (itemId: string, patch: MemoryDraftItemUpdate): Promise<Trouble | null> => {
    try {
      take(await updateMemoryDraftItem(importId, itemId, patch));
      return null;
    } catch (failure) {
      await read(); // 没收到回答的、别处改过的：看现在是什么样
      return { message: problemMessage(failure), problems: fieldProblemsOf(failure) };
    }
  };
  const choose = async (itemId: string, choice: string): Promise<void> => {
    setChoosing((state) => ({ ...state, [itemId]: choice }));
    const trouble = await edit(itemId, { choice });
    setChoosing((state) => (state[itemId] === choice ? without(state, itemId) : state));
    if (trouble) setError(trouble.message);
  };
  const save = async () => {
    if (!view || saving) return;
    setSaving(true);
    setError(null);
    try {
      take(await saveMemoryImport(importId, { revision: view.revision }));
      useChanges.getState().announce();
    } catch (failure) {
      await read(); // 没收到回答的可能已经存了（会换成存好的样子）；别处改过的看一眼再存
      setError(problemMessage(failure));
    } finally {
      setSaving(false);
    }
  };
  const discard = async () => {
    leaving.current = true;
    try {
      await discardMemoryImport(importId);
    } catch (failure) {
      if (problemOf(failure)?.code !== "not_found") {
        leaving.current = false;
        throw failure;
      }
    }
    useChanges.getState().announce();
  };
  return { view, error: view?.state === "saved" ? null : error, gone, choosing, saving, edit, choose, save, discard, reread };
}
