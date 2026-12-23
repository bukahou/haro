import assert from "node:assert/strict";
import type { ServerResponse } from "node:http";
import { after, beforeEach, test } from "node:test";

import type { Briefing } from "@/api/generated/model";

import { briefingOf } from "../testing/briefing.ts";
import { openBrowser } from "../testing/browser.ts";
import { until } from "../testing/until.ts";

const browser = await openBrowser();
const { useSession } = await import("../auth/session.ts");
const { useBriefings } = await import("./briefings.ts");
after(() => browser.close());

let asked: { edition: string; answer: (briefing: Briefing) => void; refuse: () => void }[] = [];
const { load, fold } = useBriefings.getState();
const state = () => useBriefings.getState();

beforeEach(() => {
  useSession.getState().signIn({ accessToken: "a", refreshToken: "r" });
  asked = [];
  useBriefings.setState({ today: {}, errors: {}, unfolded: {} });
  browser.serve((request, _body, response: ServerResponse) => {
    asked.push({
      edition: decodeURIComponent((request.url ?? "").split("/").at(-1) ?? ""),
      answer: (briefing) => void response.writeHead(200, { "Content-Type": "application/json" }).end(JSON.stringify(briefing)),
      refuse: () => void response.destroy(),
    });
  });
});

test("先发的读后到时，不盖掉后来读到的；两份各读各的", async () => {
  const first = load("morning");
  await until("第一次读", () => asked.length === 1);
  const second = load("morning");
  await until("第二次读", () => asked.length === 2);
  asked[1].answer(briefingOf({ title: "新的" }));
  await second;
  asked[0].answer(briefingOf({ title: "旧的" }));
  await first;
  const evening = load("evening");
  await until("读晚上那份", () => asked.length === 3);
  asked[2].answer(briefingOf({ edition: "evening", title: "晚上的" }));
  await evening;
  assert.deepEqual([state().today.morning.title, state().today.evening.title, asked.map(({ edition }) => edition)], ["新的", "晚上的", ["morning", "morning", "evening"]]);
});

test("没读到：写明原因，读到过的还留着；再读到了说明就没了", async () => {
  useBriefings.setState({ today: { morning: briefingOf() } });
  const failing = load("morning");
  await until("读", () => asked.length === 1);
  asked[0].refuse();
  await failing;
  assert.ok(state().errors.morning && state().today.morning.title === "早上的简报");
  const again = load("morning");
  await until("再读", () => asked.length === 2);
  asked[1].answer(briefingOf({ sections: [], empty_note: "今天没有要特别说的" }));
  await again;
  assert.deepEqual([state().errors, state().today.morning.empty_note], [{}, "今天没有要特别说的"]);
});

test("收起、展开只管这一天的这一份", () => {
  fold(briefingOf(), false);
  fold(briefingOf({ edition: "evening" }), true);
  assert.deepEqual(state().unfolded, { "morning 2026-12-23": false, "evening 2026-12-23": true });
});
