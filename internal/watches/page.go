package watches

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/bukahou/haro/internal/webpage"
)

// 盯网页：没变就不问模型。
//
// 第一次由模型指出要盯的在哪几行、是哪一种（Judge.Locate），记下来（pageMemo）：
//
//   - 一个值（价格、有没有货、开没开始）：那几行的字和位置都还在，就是没变，页面上别处怎么变都不管。变了才把那一带的几行交给模型看。
//   - 一串会多出来的东西（公告、招聘、新商品）：清单所在的那一块里没有没见过的行，就是没变，广告、推荐在别的块里的都不管。有没见过的才把它们交给模型看。
//
// 位置里有编号、类名，有的网站每次打开都不一样：照原来的位置找不到时，再只按一层层的标签找一遍（webpage.Shape）。值要连同前后几行都一字没变才算没变
// —— 打折时常常是原来的价格换个类名划掉、旁边多一行新的；清单认见过的行最多的那一块。
//
// 这样也找不到（改版）：整页交给模型重新找一次；还是找不到的算没看成。

// Reader 读一页（webpage.Reader 实现）。
type Reader interface {
	Read(ctx context.Context, address string) (webpage.Page, error)
}

// 页面上盯的是哪一种。
const (
	modeValue   = "value"
	modeEntries = "entries"
)

// pageMemo 是下次拿来比的。
type pageMemo struct {
	Mode    string   `json:"mode"`
	Anchors []anchor `json:"anchors,omitempty"` // 值：在哪几行
	Region  string   `json:"region,omitempty"`  // 一串东西：清单在页面的哪一块（webpage.Line.Path 的前面一段）
	Known   []string `json:"known,omitempty"`   // 一串东西：那一块里见过的行（摘要）
}

// anchor 是值所在的一行，At 是在第几行。Count 是同样位置、同样的字一共几行：「在庫なし」每个尺寸都写一遍，少了一行也是变了。
type anchor struct {
	Text  string `json:"text"`
	Path  string `json:"path"`
	At    int    `json:"at"`
	Count int    `json:"count"`
	// 位置只按标签比时用的：同样的标签、同样的字一共几行，和前后几行的摘要
	Alike int    `json:"alike,omitempty"`
	Near  string `json:"near,omitempty"`
}

// 给模型看多少、记多少（定值）。
const (
	locateRunes  = 24000 // 第一次、改版以后：整页最多这么多字，再长的只给前面的
	judgeLines   = 80    // 平常：变了的那一带最多这么多行
	nearLines    = 3     // 值那一行的前后各给几行
	movedLines   = 10    // 只按标签找到的，前后多给几行：不知道是类名每次都变，还是真的改了版
	maxKnown     = 3000  // 一串东西里，已经不在页面上的最多记着这么多行，旧的先去掉
	evidenceRune = 200   // 依据那一行、给模型看的每一行最多这么多字
	maxAnchors   = 5
)

// numbered 是给模型看的一行：Number 是它用来说是哪一行的编号。
type numbered struct {
	Number int
	Text   string
}

// pageEye 看网页。
type pageEye struct {
	reader Reader
	judge  Judge
}

func (e pageEye) look(ctx context.Context, w Watch) (reading, error) {
	page, err := e.reader.Read(ctx, w.Target.URL)
	if err != nil {
		var known *webpage.ReadError
		if errors.As(err, &known) {
			return reading{}, &UnwatchableError{Problem: Problem(known.Problem), Err: err}
		}
		return reading{}, err
	}
	out, err := e.compare(ctx, w, page)
	out.url = page.URL
	return out, err
}

func (e pageEye) compare(ctx context.Context, w Watch, page webpage.Page) (reading, error) {
	if w.Progress.Memo == "" {
		return e.locate(ctx, w, page)
	}
	var memo pageMemo
	if err := json.Unmarshal([]byte(w.Progress.Memo), &memo); err != nil { // 库里的坏了：当成改版，重新找一次
		return e.relocate(ctx, w, page)
	}
	unchanged := reading{value: w.Progress.Value, memo: w.Progress.Memo}
	if memo.Mode == modeEntries {
		region := memo.region(page.Lines)
		fresh := memo.unknown(page.Lines, region)
		switch {
		case len(region) == 0:
			return e.relocate(ctx, w, page)
		case len(fresh) == 0:
			return unchanged, nil
		}
		verdict, err := e.verdict(ctx, w, page, memo.Mode, fresh)
		if err != nil {
			return reading{}, err
		}
		memo.learn(page.Lines, region)
		out := unchanged
		if verdict.Outcome == OutcomeChanged {
			out = verdict.reading(ChangeEntries, w.Progress.Value)
		}
		return out.remember(memo)
	}
	if memo.standing(page.Lines) {
		return unchanged, nil
	}
	around := memo.around(page.Lines, nearLines, func(a anchor, line webpage.Line) bool { return a.Path == line.Path })
	if len(around) == 0 {
		if memo.moved(page.Lines) {
			return unchanged.remember(memo)
		}
		shapes := shapesOf(page.Lines)
		around = memo.around(page.Lines, movedLines, func(a anchor, line webpage.Line) bool { return shapes[line.Path] == webpage.Shape(a.Path) })
	}
	if len(around) == 0 {
		return e.relocate(ctx, w, page)
	}
	verdict, err := e.verdict(ctx, w, page, memo.Mode, around)
	if err != nil {
		return reading{}, err
	}
	if verdict.Outcome == OutcomeMissing {
		return e.relocate(ctx, w, page)
	}
	if verdict.at >= 0 {
		memo.Anchors = []anchor{anchorAt(page.Lines, verdict.at)}
	}
	out := verdict.reading(ChangeValue, w.Progress.Value)
	if verdict.Outcome == OutcomeSame || sameText(verdict.Value, w.Progress.Value) { // 只是写法、旁边的字变了
		out = unchanged
	}
	return out.remember(memo)
}

// locate 第一次看：整页交给模型找要盯的在哪。
func (e pageEye) locate(ctx context.Context, w Watch, page webpage.Page) (reading, error) {
	lines, cut := wholePage(page.Lines)
	request := LocateRequest{Watch: w, Title: page.Title, URL: page.URL, Lines: lines, Cut: cut}
	var place Location
	for attempt := range 2 {
		var err error
		if place, err = e.judge.Locate(ctx, request); err != nil {
			return reading{}, err
		}
		if !place.Found {
			return reading{}, &UnwatchableError{Problem: ProblemLost, Err: errors.New("页面上没有要盯的")}
		}
		var at []int
		for _, number := range place.Lines {
			if number >= 1 && number <= len(lines) && !slices.Contains(at, number-1) && len(at) < maxAnchors {
				at = append(at, number-1)
			}
		}
		holds := slices.IndexFunc(at, func(i int) bool { return containsText(page.Lines[i].Text, place.Value) })
		if holds < 0 || strings.TrimSpace(place.Value) == "" {
			if attempt == 0 {
				request.Retry = true
				continue
			}
			break
		}
		out := reading{first: true, value: place.Value, evidence: cutText(page.Lines[at[holds]].Text)}
		memo := pageMemo{Mode: modeValue}
		if place.Entries {
			memo = pageMemo{Mode: modeEntries, Region: webpage.Container(pathsOf(page.Lines, at))}
			memo.learn(page.Lines, within(page.Lines, memo.Region))
		} else {
			for _, i := range at {
				memo.Anchors = append(memo.Anchors, anchorAt(page.Lines, i))
			}
		}
		return out.remember(memo)
	}
	return reading{}, &UnwatchableError{Problem: ProblemUnclear, Err: errors.New("模型指的那几行里没有它说的值")}
}

// relocate 改版以后重新找：找到了，值和上次不一样的再问一次是不是他要的变化。
func (e pageEye) relocate(ctx context.Context, w Watch, page webpage.Page) (reading, error) {
	found, err := e.locate(ctx, w, page)
	if err != nil {
		return reading{}, err
	}
	out := reading{value: found.value, memo: found.memo, evidence: found.evidence}
	if w.Progress.Value == "" || sameText(found.value, w.Progress.Value) {
		return out, nil
	}
	var memo pageMemo
	if err := json.Unmarshal([]byte(found.memo), &memo); err != nil {
		return reading{}, err
	}
	if memo.Mode == modeEntries { // 清单整个换了样子，哪些是新的说不清：从这次起重新数
		return out, nil
	}
	verdict, err := e.verdict(ctx, w, page, memo.Mode, memo.around(page.Lines, nearLines, func(a anchor, line webpage.Line) bool { return a.Path == line.Path }))
	if err != nil || verdict.Outcome == OutcomeMissing || verdict.Outcome == OutcomeSame {
		return out, err
	}
	changed := verdict.reading(ChangeValue, w.Progress.Value)
	changed.memo = found.memo
	return changed, nil
}

// checked 是核对过的判断：依据的那一行在页面上（at 是第几行；没变的可以没有，是 -1），值是从那一行抄的。
type checked struct {
	Verdict
	at       int
	evidence string
}

func (c checked) reading(change Change, previous string) reading {
	return reading{value: c.Value, previous: previous, change: change, wanted: c.Outcome == OutcomeChanged, note: c.Note, evidence: c.evidence}
}

// verdict 把 lines（页面的第几行）交给模型判断，核对它说的依据：那一行要在给它看的里面，值要是从那一行抄的。对不上的请它再看一次，还不行就算没看清。
func (e pageEye) verdict(ctx context.Context, w Watch, page webpage.Page, mode string, lines []int) (checked, error) {
	request := JudgeRequest{Watch: w, Title: page.Title, URL: page.URL, Entries: mode == modeEntries}
	for _, i := range lines {
		request.Lines = append(request.Lines, numbered{Number: i + 1, Text: cutText(page.Lines[i].Text)})
	}
	for range 2 {
		verdict, err := e.judge.Judge(ctx, request)
		if err != nil {
			return checked{}, err
		}
		if verdict.Outcome == OutcomeMissing || mode == modeEntries && verdict.Outcome != OutcomeChanged {
			return checked{Verdict: verdict}, nil
		}
		if at := verdict.Line - 1; slices.Contains(lines, at) && strings.TrimSpace(verdict.Value) != "" && containsText(page.Lines[at].Text, verdict.Value) {
			return checked{Verdict: verdict, at: at, evidence: cutText(page.Lines[at].Text)}, nil
		}
		if verdict.Outcome == OutcomeSame { // 没变的不一定写依据：原来的值还在哪一行就是哪一行
			at := slices.IndexFunc(lines, func(i int) bool { return containsText(page.Lines[i].Text, w.Progress.Value) })
			if at >= 0 {
				at = lines[at]
			}
			return checked{Verdict: verdict, at: at}, nil
		}
		request.Retry = true
	}
	return checked{}, &UnwatchableError{Problem: ProblemUnclear, Err: errors.New("模型说的值在它指的那一行里没有")}
}

// standing 判断值所在的几行都还在原来的位置、一个字没变。
func (m pageMemo) standing(lines []webpage.Line) bool {
	return !slices.ContainsFunc(m.Anchors, func(a anchor) bool { return countLines(lines, a.Text, a.Path) != a.Count })
}

// moved 判断值所在的几行是不是只换了编号、类名：标签一层层一样，连同前后几行一个字没变，同样的字也没有多、没有少。是的话记下新的位置。
func (m *pageMemo) moved(lines []webpage.Line) bool {
	shapes, now := shapesOf(lines), slices.Clone(m.Anchors)
	for k, a := range m.Anchors {
		shape, found, alike := webpage.Shape(a.Path), -1, 0
		for i, line := range lines {
			if line.Text != a.Text || shapes[line.Path] != shape {
				continue
			}
			alike++
			if nearOf(lines, i) == a.Near && (found < 0 || max(i-a.At, a.At-i) < max(found-a.At, a.At-found)) {
				found = i
			}
		}
		if found < 0 || alike != a.Alike {
			return false
		}
		now[k] = anchorAt(lines, found)
	}
	m.Anchors = now
	return true
}

// region 是清单在页面的哪一块（第几行）。照原来的位置没有的，在标签一层层一样的几块里认见过的行最多的那一块，记下它的位置；都没见过的是空的。
func (m *pageMemo) region(lines []webpage.Line) []int {
	if at := within(lines, m.Region); len(at) > 0 {
		return at
	}
	known, shape, depth := setOf(m.Known), webpage.Shape(m.Region), webpage.Depth(m.Region)
	seen, best := map[string]int{}, ""
	for _, line := range lines {
		container, ok := line.Outer(depth)
		if !ok || !known[digestOf(line.Text)] || webpage.Shape(container) != shape {
			continue
		}
		if seen[container]++; seen[container] > seen[best] {
			best = container
		}
	}
	if best == "" {
		return nil
	}
	m.Region = best
	return within(lines, best)
}

// around 是值所在的那一带：和原来是同一处（same）的那几行（一张大表里有很多行时，离原来最近的先要），和它们的前后各 near 行。都没有了的是空的。
func (m pageMemo) around(lines []webpage.Line, near int, same func(a anchor, line webpage.Line) bool) []int {
	distance := map[int]int{} // 位置一样的是哪几行，离原来多远
	for i, line := range lines {
		for _, a := range m.Anchors {
			if away := max(i-a.At, a.At-i); same(a, line) {
				if known, ok := distance[i]; !ok || away < known {
					distance[i] = away
				}
			}
		}
	}
	closest := slices.SortedFunc(maps.Keys(distance), func(a, b int) int { return cmp.Or(cmp.Compare(distance[a], distance[b]), cmp.Compare(a, b)) })
	shown := map[int]bool{}
	for _, i := range closest {
		if len(shown) >= judgeLines {
			break
		}
		for j := max(0, i-near); j <= min(len(lines)-1, i+near); j++ {
			shown[j] = true
		}
	}
	return slices.Sorted(maps.Keys(shown))
}

// unknown 是 region（第几行）里没见过的，最多 judgeLines 行。
func (m pageMemo) unknown(lines []webpage.Line, region []int) []int {
	known := setOf(m.Known)
	var fresh []int
	for _, i := range region {
		if !known[digestOf(lines[i].Text)] && len(fresh) < judgeLines {
			fresh = append(fresh, i)
		}
	}
	return fresh
}

// learn 记下 region 里的行都见过了。现在还在上面的一条都不能忘（忘了就天天当成新的），已经不在的最多留 maxKnown 条，去掉最早记的。
func (m *pageMemo) learn(lines []webpage.Line, region []int) {
	here := map[string]bool{}
	var now []string
	for _, i := range region {
		if digest := digestOf(lines[i].Text); !here[digest] {
			here[digest] = true
			now = append(now, digest)
		}
	}
	gone := slices.DeleteFunc(slices.Clone(m.Known), func(digest string) bool { return here[digest] })
	m.Known = append(lastOf(gone, maxKnown), now...)
}

func setOf(items []string) map[string]bool {
	set := make(map[string]bool, len(items))
	for _, item := range items {
		set[item] = true
	}
	return set
}

// remember 把下次拿来比的写进 r。
func (r reading) remember(memo any) (reading, error) {
	data, err := json.Marshal(memo)
	r.memo = string(data)
	return r, err
}

func anchorAt(lines []webpage.Line, i int) anchor {
	at := anchor{Text: lines[i].Text, Path: lines[i].Path, At: i, Count: countLines(lines, lines[i].Text, lines[i].Path), Near: nearOf(lines, i)}
	shape := webpage.Shape(at.Path)
	for _, line := range lines {
		if line.Text == at.Text && webpage.Shape(line.Path) == shape {
			at.Alike++
		}
	}
	return at
}

// nearOf 是第 i 行和它前后几行的摘要。
func nearOf(lines []webpage.Line, i int) string {
	var near strings.Builder
	for _, line := range lines[max(0, i-nearLines):min(len(lines), i+nearLines+1)] {
		near.WriteString(line.Text + "\n")
	}
	return digestOf(near.String())
}

// shapesOf 是每一行的位置只看标签的样子，按位置存（同一处的只算一遍）。
func shapesOf(lines []webpage.Line) map[string]string {
	shapes := map[string]string{}
	for _, line := range lines {
		if _, done := shapes[line.Path]; !done {
			shapes[line.Path] = webpage.Shape(line.Path)
		}
	}
	return shapes
}

func countLines(lines []webpage.Line, text, path string) (count int) {
	for _, line := range lines {
		if line.Text == text && line.Path == path {
			count++
		}
	}
	return count
}

func within(lines []webpage.Line, region string) (at []int) {
	for i, line := range lines {
		if line.Within(region) {
			at = append(at, i)
		}
	}
	return at
}

func pathsOf(lines []webpage.Line, at []int) (paths []string) {
	for _, i := range at {
		paths = append(paths, lines[i].Path)
	}
	return paths
}

// wholePage 是整页给模型看的几行（行号从 1 起，和页面的第几行一致）；太长的只给前面的，cut 是后面还有几行。
func wholePage(lines []webpage.Line) (shown []numbered, cut int) {
	runes := 0
	for i, line := range lines {
		text := cutText(line.Text)
		if runes += len([]rune(text)); runes > locateRunes {
			return shown, len(lines) - i
		}
		shown = append(shown, numbered{Number: i + 1, Text: text})
	}
	return shown, 0
}

func cutText(text string) string {
	if runes := []rune(text); len(runes) > evidenceRune {
		return string(runes[:evidenceRune]) + "…"
	}
	return text
}

// digestOf 是一行的摘要：记着见过没有，不用存原文。
func digestOf(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:6])
}

// containsText、sameText 比的时候不看空白：页面排版时加的空格，模型抄的时候多半没有。
func containsText(line, value string) bool { return strings.Contains(squeezed(line), squeezed(value)) }

func sameText(a, b string) bool { return squeezed(a) == squeezed(b) }

func squeezed(text string) string { return strings.Join(strings.Fields(text), "") }
