import assert from "node:assert/strict";
import type { ServerResponse } from "node:http";
import { after, beforeEach, test } from "node:test";

import type { Todo } from "@/api/generated/model";

import { openBrowser } from "../../testing/browser.ts";

const browser = await openBrowser();
const { createElement } = await import("react");
const { render } = await import("../../testing/render.ts");
const { useSession } = await import("../../auth/session.ts");
const { useOverlay } = await import("../overlay.tsx");
const { useTodoTick } = await import("./useTodoTick.ts");
after(() => browser.close());

type Tick = ReturnType<typeof useTodoTick>;
function Holder({ hold }: { hold: (tick: Tick) => void }) {
  hold(useTodoTick());
  return null;
}
let tick: Tick = async () => undefined;
render(createElement(Holder, { hold: (found) => void (tick = found) }));

const todoOf = (id: number, done: boolean): Todo => ({
  todo_id: id, title: "倒垃圾", notes: "", due: null, due_label: null, due_date_label: null, rrule: null, repeat_label: null, standing: done ? "done" : "undated",
  done_at: done ? "2026-12-23T03:00:00Z" : null, done_label: done ? "12月23日 12:00 办完" : null, can_toggle: true, toggle_note: null, created_at: "", updated_at: "",
});
const json = (response: ServerResponse, body: unknown) => void response.writeHead(200, { "Content-Type": "application/json" }).end(JSON.stringify(body));
const refuse = (response: ServerResponse, detail: string) =>
  void response.writeHead(409, { "Content-Type": "application/problem+json" }).end(JSON.stringify({ code: "conflict", title: "Conflict", status: 409, detail }));
let asked: string[] = [];
let answer: (path: string, response: ServerResponse) => void;
beforeEach(() => {
  asked = [];
  useSession.getState().signIn({ accessToken: "a", refreshToken: "r" });
  useOverlay.setState({ toast: null });
  browser.serve((request, _body, response) => {
    const path = (request.url ?? "").replace("/api/v1", "");
    if (path.startsWith("/me/overview")) return json(response, {});
    asked.push(path);
    answer(path, response);
  });
});
const toast = () => useOverlay.getState().toast;

test("打勾：提示是服务端写的那一句，点「撤销」取消打勾", async () => {
  answer = (path, response) => json(response, path.endsWith("/complete") ? { todo: todoOf(1, true), next: null, message: "办完了，下一次是下周三" } : todoOf(1, false));
  await tick(todoOf(1, false));
  assert.deepEqual([toast()?.text, toast()?.action?.label], ["办完了，下一次是下周三", "撤销"]);
  await toast()?.action?.run();
  assert.deepEqual(asked, ["/todos/1/complete", "/todos/1/reopen"]);
  assert.deepEqual([toast()?.text, toast()?.action], ["又变回没办的了", undefined]);
});

test("撤销不了：写服务端给的原因；没收到回答的说不知道撤销成了没有", async () => {
  answer = (path, response) =>
    path.endsWith("/complete") ? json(response, { todo: todoOf(2, true), next: null, message: "办完了" }) : refuse(response, "下一次已经改过，取消不了");
  await tick(todoOf(2, false));
  const undo = toast()?.action?.run;
  await undo?.();
  assert.equal(toast()?.text, "下一次已经改过，取消不了");
  answer = (_path, response) => void response.destroy();
  await undo?.();
  assert.match(toast()?.text ?? "", /不知道撤销成了没有/);
});

test("打不上勾：提示写服务端给的原因，没有「撤销」；没收到回答的不出提示（写在那一件下面）", async () => {
  answer = (_path, response) => refuse(response, "这一件已经办完了");
  await tick(todoOf(3, false));
  assert.deepEqual([toast()?.text, toast()?.action], ["这一件已经办完了", undefined]);
  useOverlay.setState({ toast: null });
  answer = (_path, response) => void response.destroy();
  await tick(todoOf(4, false));
  assert.equal(toast(), null);
});
