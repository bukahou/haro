"use client";

// haro 的回答是 Markdown（契约 ReplyBlock.text）。不渲染里面的 HTML（react-markdown 默认不渲染）；链接在新标签页打开。
// 表格：宽屏是普通的表格；手机上每一行拆成一张卡片（各项目同一个规矩），每个格子前面写上它那一列的标题（labelTableCells 记在 data-th 上）。
import { Children, Component, isValidElement } from "react";
import { useTranslations } from "next-intl";
import ReactMarkdown, { type Components } from "react-markdown";
import remarkGfm from "remark-gfm";

// 链接写着的字可以是任何东西（包括另一个网址），内容又可能来自外面的网页：字里看不出去哪个网站时，在后面写明
function siteOf(href: string | undefined): string | null {
  try {
    const url = new URL(href ?? "");
    return url.protocol === "http:" || url.protocol === "https:" ? url.host : null;
  } catch {
    return null;
  }
}

const wordsOf = (children: React.ReactNode): string =>
  Children.toArray(children)
    .map((child) => (typeof child === "string" || typeof child === "number" ? String(child) : isValidElement<{ children?: React.ReactNode }>(child) ? wordsOf(child.props.children) : ""))
    .join("");

function OutsideLink({ href, children }: { href?: string; children?: React.ReactNode }) {
  const site = siteOf(href);
  const shown = siteOf(wordsOf(children).trim()) === site; // 写着的就是这个网站的网址
  return (
    <a href={href} target="_blank" rel="noopener noreferrer">
      {children}
      {site && !shown && <span className="cap"> ({site})</span>}
    </a>
  );
}

const components: Components = {
  a: ({ href, children }) => <OutsideLink href={href}>{children}</OutsideLink>,
  // 图片不自动加载：回答里的内容可能来自外面的网页，一加载就等于去访问那个地址。只给一个链接
  img: ({ src, alt }) =>
    typeof src === "string" && src ? (
      <a href={src} target="_blank" rel="noopener noreferrer">
        {alt || src}
      </a>
    ) : null,
  table: ({ children }) => (
    <div className="table-scroll">
      <table className="cardify">{children}</table>
    </div>
  ),
};

// HAST（rehype 的语法树）里用到的那几样字段
interface HastNode {
  type: string;
  tagName?: string;
  value?: string;
  properties?: Record<string, unknown>;
  children?: HastNode[];
}

const childrenOf = (node: HastNode, ...tags: string[]) =>
  (node.children ?? []).filter((child) => child.type === "element" && tags.includes(child.tagName ?? ""));

const textOf = (node: HastNode): string => (node.type === "text" ? (node.value ?? "") : (node.children ?? []).map(textOf).join(""));

// labelTableCells 是 rehype 插件：表头每一列的文字记到下面同一列的每个格子上（data-th），手机上拆成卡片时显示在格子前面
function labelTableCells() {
  const visit = (node: HastNode) => {
    if (node.type === "element" && node.tagName === "table") {
      const headRow = childrenOf(node, "thead").flatMap((head) => childrenOf(head, "tr"))[0];
      const titles = headRow ? childrenOf(headRow, "th", "td").map(textOf) : [];
      for (const row of childrenOf(node, "tbody").flatMap((body) => childrenOf(body, "tr"))) {
        childrenOf(row, "td", "th").forEach((cell, index) => {
          if (titles[index]) cell.properties = { ...cell.properties, dataTh: titles[index] };
        });
      }
      return;
    }
    for (const child of node.children ?? []) visit(child);
  };
  return (tree: HastNode) => visit(tree);
}

// 一条回答画不出来（嵌套得太深之类）时只坏这一条，不连累整页
class ReplyBoundary extends Component<{ fallback: React.ReactNode; children: React.ReactNode }, { broken: boolean }> {
  state = { broken: false };
  static getDerivedStateFromError() {
    return { broken: true };
  }
  render() {
    return this.state.broken ? this.props.fallback : this.props.children;
  }
}

export function Markdown({ text }: { text: string }) {
  const t = useTranslations("crash");
  return (
    <ReplyBoundary fallback={<span className="cap">{t("reply")}</span>}>
      <ReactMarkdown remarkPlugins={[remarkGfm]} rehypePlugins={[labelTableCells]} components={components}>
        {text}
      </ReactMarkdown>
    </ReplyBoundary>
  );
}
