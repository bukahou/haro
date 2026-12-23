"use client";

// 读一个接口：加载中 / 出错（服务端写好的说明）/ 数据，reload 重新读。load 要是稳定的函数（模块里的函数或 useCallback）。
// live：主人的日程、账目、记忆这些，开着的时候在别处改了（撤销、还在答的对话里改的）就重新读。
import { useCallback, useEffect, useRef, useState } from "react";

import { problemMessage } from "@/api/problem";
import { useChanges } from "@/stores/changes";

export interface Loaded<T> {
  data: T | null;
  error: string | null;
  loading: boolean;
  reload: () => Promise<boolean>; // 读到了没有
}

export function useApi<T>(load: () => Promise<T>, { live = false }: { live?: boolean } = {}): Loaded<T> {
  const touched = useChanges((changes) => (live ? changes.touched : 0));
  const [state, setState] = useState<{ load: () => Promise<T>; data: T | null; error: string | null; loading: boolean }>({
    load,
    data: null,
    error: null,
    loading: true,
  });
  const latest = useRef(0); // 第几次读：先发的后到时不能盖掉后发的
  const reload = useCallback(async () => {
    const turn = ++latest.current;
    try {
      const data = await load();
      if (turn === latest.current) setState({ load, data, error: null, loading: false });
      return true;
    } catch (error) {
      if (turn === latest.current) {
        setState((previous) => ({ load, data: previous.load === load ? previous.data : null, error: problemMessage(error), loading: false }));
      }
      return false;
    }
  }, [load]);
  useEffect(() => void reload(), [reload, touched]);
  // 换了要读的东西（翻月、换搜索词）：旧的不再给，不然新的标题下面是旧的数据
  const { data, error, loading } = state.load === load ? state : { data: null, error: null, loading: true };
  return { data, error, loading, reload };
}

// useAction 包一个会改东西的请求：进行中不能再点；出错时给服务端写好的说明，成功后调 done（例如重新读列表）。
export function useAction<A extends unknown[]>(run: (...args: A) => Promise<unknown>, done?: () => void) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const act = useCallback(
    async (...args: A) => {
      setBusy(true);
      setError(null);
      try {
        await run(...args);
        done?.();
        return true;
      } catch (failure) {
        setError(problemMessage(failure));
        return false;
      } finally {
        setBusy(false);
      }
    },
    [run, done],
  );
  return { act, busy, error };
}
