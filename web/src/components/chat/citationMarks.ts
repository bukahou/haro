// 在回答里标出处：接口把文字按引用分成几段（passages），每一段写明引用了哪几条；这里在那一段的末尾放一个标。
// 不往 Markdown 的原文里插字（列表、表格、代码、链接会坏）：先照平常解析，再按原文里的位置在语法树上找到那一处放。
import type { ReplyBlock, TextPassage } from "@/api/generated/model";

export interface CitationMark {
  end: number; // 原文里的位置：标放在这之前最后一个字的后面
  numbers: number[]; // 引用的是哪几条（CitedSource.number）
}

export interface AnswerText {
  text: string;
  marks: CitationMark[];
  tail: string | null; // 系统补在末尾的那句说明（到了输出上限），已经从 text 里去掉了
}

// answerTextOf 把一块文字分成回答本身、标在哪里、系统补的那句。对不上的（几段接起来不是 text）不标，文字照样显示
export function answerTextOf(block: ReplyBlock): AnswerText {
  const whole = block.text ?? "";
  const tail = block.tail_note && whole.endsWith(block.tail_note) ? block.tail_note : null;
  const text = tail ? whole.slice(0, -tail.length) : whole;
  const passages = block.passages ?? [];
  return { text, tail, marks: passages.map((passage) => passage.text).join("") === whole ? marksOf(passages, text) : [] };
}

function marksOf(passages: TextPassage[], text: string): CitationMark[] {
  const marks: CitationMark[] = [];
  let start = 0;
  for (const passage of passages) {
    const end = Math.min(start + passage.text.length, text.length);
    const written = text.slice(start, end).trimEnd();
    if (passage.sources?.length && written) marks.push({ end: start + written.length, numbers: passage.sources });
    start += passage.text.length;
  }
  return marks;
}

// HAST（rehype 的语法树）里用到的那几样字段
export interface HastNode {
  type: string;
  tagName?: string;
  value?: string;
  properties?: Record<string, unknown>;
  children?: HastNode[];
  position?: { start: { offset?: number }; end: { offset?: number } };
}

const startOf = (node: HastNode) => node.position?.start.offset ?? null;
const endOf = (node: HastNode) => node.position?.end.offset ?? null;

const inline = new Set(["strong", "em", "del"]); // 能在里面、也能在后面放标的
const whole = new Set(["a", "code", "pre", "img"]); // 不在里面放：链接里不能再有能点的，代码一个字都不能多

// 一条路：从最上面一层一层往下，每一层是在哪个节点里、第几个
type Path = { parent: HastNode; index: number }[];

// lastBefore 找原文里 end 之前开始的最后一样东西（文字、链接、代码、图片）
function lastBefore(node: HastNode, end: number, path: Path = []): Path | null {
  let found: Path | null = null;
  (node.children ?? []).forEach((child, index) => {
    const here = [...path, { parent: node, index }];
    const leaf = child.type === "text" || child.type === "raw" || whole.has(child.tagName ?? "");
    if (!leaf) found = lastBefore(child, end, here) ?? found;
    else if ((startOf(child) ?? Infinity) < end && (child.type !== "text" || child.value?.trim())) found = here;
  });
  return found;
}

// valueIndexAt 是原文里的位置 offset 对应到这段文字的第几个字：原文里转义的反斜杠、&amp; 这类、换行后的缩进，显示出来时没有
function valueIndexAt(source: string, value: string, length: number): number {
  let index = 0;
  for (let at = 0; at < length && index < value.length; at++) {
    const entity = source[at] === "&" ? /^&#?\w{1,31};/.exec(source.slice(at, at + 34))?.[0] : undefined;
    if (entity && !value.startsWith(entity, index)) {
      at += entity.length - 1;
      index++;
    } else if (source[at] === value[index]) index++;
  }
  return index;
}

function place(tree: HastNode, source: string, { end, numbers }: CitationMark) {
  const path = lastBefore(tree, end);
  if (!path) return;
  const mark: HastNode = { type: "element", tagName: "sup", properties: { dataCites: numbers.join(" ") }, children: [] };
  let { parent, index } = path[path.length - 1];
  const leaf = (parent.children ?? [])[index];
  const siblings = () => (parent.children ??= []);
  const cell = path.map((step) => (step.parent.children ?? [])[step.index]).find((node) => node.tagName === "td");
  if (leaf.type === "text" && end < (endOf(leaf) ?? 0)) { // 在一段文字的中间：从那里断开
    const from = startOf(leaf) ?? 0;
    const cut = valueIndexAt(source.slice(from, endOf(leaf) ?? undefined), leaf.value ?? "", end - from);
    siblings().splice(
      index,
      1,
      { ...leaf, value: leaf.value?.slice(0, cut), position: { start: { offset: from }, end: { offset: end } } },
      mark,
      { ...leaf, value: leaf.value?.slice(cut), position: { start: { offset: end }, end: leaf.position!.end } },
    );
  } else {
    for (let up = path.length - 2; up >= 0 && inline.has(parent.tagName ?? "") && (endOf(parent) ?? Infinity) <= end; up--) ({ parent, index } = path[up]); // 粗体、斜体整个写完了：标放在它外面
    siblings().splice(index + 1, 0, leaf.tagName === "pre" ? { type: "element", tagName: "p", properties: {}, children: [mark] } : mark);
  }
  // 手机上表格的一行拆成一张卡片，格子里的几样东西会各占一边：包成一样
  if (cell && !(cell.children?.length === 1 && cell.children[0].properties?.dataCell)) {
    cell.children = [{ type: "element", tagName: "span", properties: { dataCell: true }, children: cell.children }];
  }
}

// placeCitations 是 rehype 插件：从后往前放，前面的位置不会跟着动
export function placeCitations({ marks }: { marks: CitationMark[] }) {
  return (tree: HastNode, file: { value: unknown }) => {
    for (const mark of [...marks].reverse()) place(tree, String(file.value), mark);
  };
}
