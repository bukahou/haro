import assert from "node:assert/strict";
import { after, test } from "node:test";

import type { TextPassage } from "@/api/generated/model";

import { openBrowser } from "../../testing/browser.ts";

const browser = await openBrowser();
const { createElement } = await import("react");
const { render } = await import("../../testing/render.ts");
const { Markdown } = await import("./Markdown.tsx");
const { answerTextOf } = await import("./citationMarks.ts");
after(() => browser.close());

// 写法：几段，「引用了哪几条」跟在后面。标画成 [1]
type Piece = string | [string, ...number[]];
const passagesOf = (pieces: Piece[]): TextPassage[] => pieces.map((piece) => (typeof piece === "string" ? { text: piece, sources: [] } : { text: piece[0], sources: piece.slice(1) as number[] }));
const plain = (text: string) => render(createElement(Markdown, { text }));
function marked(...pieces: Piece[]) {
  const passages = passagesOf(pieces);
  const { text, marks } = answerTextOf({ type: "text", text: passages.map((passage) => passage.text).join(""), passages });
  return render(createElement(Markdown, { text, marks, onCite: () => undefined }))
    .replace(/<button[^>]*aria-label="出处 (\d+)"[^>]*>\1<\/button>/g, "[$1]")
    .replace(/<sup class="cites">([^<]*)<\/sup>/g, "$1");
}
// 去掉标以后，和没有出处时一模一样：格式没坏
const intact = (html: string, text: string) => assert.equal(html.replace(/\[\d+\]/g, "").replace(/<span data-cell="true">(.*?)<\/span>/gs, "$1").replace("<p></p>", ""), plain(text));

test("一段话里：标在那一句的后面，同一处几条挨着", () => {
  const html = marked("查到了：", ["甲 100 円，", 1, 2], ["乙贵一倍。", 3], "别的没查。");
  assert.equal(html, "<p>查到了：甲 100 円，[1][2]乙贵一倍。[3]别的没查。</p>");
});

test("列表：标在那一项的末尾；段落的末尾带着换行、下一项的减号也不会标到下一项去", () => {
  assert.equal(marked("- ", ["甲便宜\n- ", 1], ["乙结实\n", 2], "- 丙").replaceAll("\n", ""), "<ul><li>甲便宜[1]</li><li>乙结实[2]</li><li>丙</li></ul>");
  const text = "1. 一\n   第二行\n2. 二";
  intact(marked(["1. 一\n   第二行", 1], ["\n2. 二", 2]), text);
  assert.match(marked(["1. 一\n   第二行", 1], ["\n2. 二", 2]), /第二行\[1\].*二\[2\]/s);
});

test("表格：标在格子里，不在格子之间；手机上格子里的几样东西包成一样", () => {
  const text = "| 品名 | 价格 |\n| --- | --- |\n| 甲 | 100 円 |\n| 乙 | 200 円 |";
  const html = marked("| 品名 | 价格 |\n| --- | --- |\n| 甲 | ", ["100 円", 1], " |\n", ["| 乙 | 200 円 |", 2, 3]);
  assert.match(html, /<td data-th="价格"><span data-cell="true">100 円\[1\]<\/span><\/td>/);
  assert.match(html, /<td data-th="价格"><span data-cell="true">200 円\[2\]\[3\]<\/span><\/td>/);
  assert.match(html, /<td data-th="品名">甲<\/td>/);
  intact(html, text);
});

test("代码、链接、粗体：标放在外面，一个字都不多", () => {
  const code = "跑这个：\n\n```sh\nnpm run build\n```\n\n就好。";
  const html = marked(["跑这个：\n\n```sh\nnpm run", 1], [" build\n```", 2], "\n\n就好。");
  assert.match(html, /<pre><code class="language-sh">npm run build\n<\/code><\/pre><p>\[1\]<\/p><p>\[2\]<\/p>/);
  intact(html.replace("<p>[1]</p><p>[2]</p>", ""), code);
  assert.equal(marked(["用 `go vet", 1], ["` 查", 2]), "<p>用 <code>go vet</code>[1] 查[2]</p>");
  assert.match(marked(["见[官网](https://a.example/x", 1], ")。"), /<\/a>\[1\]。/);
  assert.equal(marked("**", ["甲最便宜", 1], "**，", ["*乙*", 2]), "<p><strong>甲最便宜[1]</strong>，<em>乙</em>[2]</p>");
  assert.equal(marked(["**甲最便宜**", 1], "。"), "<p><strong>甲最便宜</strong>[1]。</p>");
});

test("中日文混排、表情、转义、&amp; 这类：位置照原文算，不错位", () => {
  assert.equal(marked(["ロピアの牛乳は 198 円🥛、", 1], "比三和便宜。"), "<p>ロピアの牛乳は 198 円🥛、[1]比三和便宜。</p>");
  assert.equal(marked("A\\*B ", ["C &amp;amp; D，", 1], "E"), "<p>A*B C &amp;amp; D，[1]E</p>");
  assert.equal(marked(["甲 &copy; 乙，", 1], "丙"), "<p>甲 © 乙，[1]丙</p>");
  assert.equal(marked("# ", ["标题", 1], "\n\n正文"), "<h1>标题[1]</h1>\n<p>正文</p>");
});

test("对不上的不标，文字照样在；没引用时一模一样；脚注的上标不受影响", () => {
  const passages = passagesOf([["少了一截", 1]]);
  assert.deepEqual(answerTextOf({ type: "text", text: "少了一截的回答", passages }).marks, []);
  assert.deepEqual(answerTextOf({ type: "text" }), { text: "", tail: null, marks: [] });
  for (const text of ["一段", "- 一\n- 二", "| a |\n| - |\n| 1 |", "注[^1]\n\n[^1]: 说明"]) assert.equal(marked(text), plain(text));
  assert.deepEqual(marked([" \n", 1], "空白的一段不标"), plain("\n空白的一段不标"));
});

test("系统补在末尾的那句拿出来另外写，标不会落在它上面；末尾不是它时原样", () => {
  const passages = passagesOf(["甲", ["乙（没写完）", 1]]);
  assert.deepEqual(answerTextOf({ type: "text", text: "甲乙（没写完）", tail_note: "（没写完）", passages }), { text: "甲乙", tail: "（没写完）", marks: [{ end: 2, numbers: [1] }] });
  assert.deepEqual(answerTextOf({ type: "text", text: "甲乙", tail_note: "（没写完）" }), { text: "甲乙", tail: null, marks: [] });
});
