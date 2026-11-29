package sqliteschema

import "strings"

// ContainsPattern 是「含有 text」的 LIKE 模式：text 里的 \、%、_ 照字面比（配 `LIKE ? ESCAPE '\'` 用）。
// 只比子串、不分词，各种文字都一样。
func ContainsPattern(text string) string {
	return "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(text) + "%"
}
