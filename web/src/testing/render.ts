// 把一块画面渲染成 HTML（界面文字是真的那一份），测试看写了什么、缺字段和没见过的值时坏不坏。先 openBrowser 再动态 import 这个文件。
import { createElement, type ReactElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";

import { IntlProvider } from "@/i18n/IntlProvider";

export const render = (element: ReactElement): string => renderToStaticMarkup(createElement(IntlProvider, null, element));
export const wordsOf = (html: string): string => html.replace(/<[^>]+>/g, " ").replace(/\s+/g, " ").trim();
