package watches

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/bukahou/haro/internal/mailbox"
)

// 盯邮箱：主人不在场，haro 自己去看。
//
//   - 只搜主人定了条件的信（mailbox.Conditions）；执行的一方只放行搜信、读信两个只读工具（connectors.Service.ReadUnattended）。
//   - 按每一封算：见过的不再看，同一个会话里又来了符合的照样看。没见过的，发件人、标题、开头一小段交给模型看是不是主人要的；不够判断的几封才取正文。
//   - 告诉他的那句不写信的内容（tell.go），主对话、摘要、记忆里都没有；内容只存在这里，App 里、认出本人时才给看。
//   - 邮箱断开了、授权过期、家里的终端不用凭证也能连：马上停下来告诉他去弄，不算「读不到」。

// 记多少、给模型多少（定值）。
const (
	maxMailKnown   = 1000
	lettersAtOnce  = 20 // 一次给模型几封
	letterBatches  = 2  // 看一次最多给几批：再多的下次接着看
	maxBodies      = 3  // 一批里最多取几封的正文；再多的、看了正文还拿不准的，当成要的
	bodyRunes      = 3000
	firstMailDays  = 30 // 第一次往回看多少天：现在符合的最近一封是哪封，好让主人知道条件写对了
	mailLookAgain  = 48 * time.Hour
	maxSenderRunes = 80
)

// mailMemo 是下次拿来比的。
type mailMemo struct {
	Known   []string `json:"known,omitempty"` // 见过的信、说过的会话（编号的摘要）
	Checked int64    `json:"checked"`         // 看到了什么时候的（Unix 秒）
	// Withheld 是 Known 里，没给看内容、只说过「有几封」的会话：后来给看了，那时就有的几封不再说一遍。nil = 以前的程序存的，分不出来，按 Known 的都算
	Withheld []string `json:"withheld"`
}

// mailReading 是看到的一封（Progress.Value、Check.Value 的写法）；Withheld 不为 0 时是有几封新的、邮箱不给看内容。
type mailReading struct {
	Sender   string `json:"sender,omitempty"`
	Subject  string `json:"subject,omitempty"`
	Withheld int    `json:"withheld,omitempty"`
}

func (r mailReading) String() string {
	data, _ := json.Marshal(r) // 只有字和数，不会出错
	return string(data)
}

// mailEye 看邮箱。
type mailEye struct {
	mailbox  mailbox.Mailbox
	homeOpen bool // 家里的终端不用凭证也能连
	judge    Judge
	now      func() time.Time
	logger   *slog.Logger
}

func (e mailEye) look(ctx context.Context, w Watch) (reading, error) {
	switch {
	case e.mailbox == nil:
		return reading{}, &UnwatchableError{Problem: ProblemNoConnectors, Err: mailbox.ErrNotConnected}
	case e.homeOpen:
		return reading{}, &UnwatchableError{Problem: ProblemHomeOpen, Err: errors.New("家里的终端不用凭证也能连")}
	}
	now := e.now()
	first := w.Progress.Memo == ""
	memo := mailMemo{Checked: now.AddDate(0, 0, -firstMailDays).Unix()}
	if !first && json.Unmarshal([]byte(w.Progress.Memo), &memo) != nil { // 库里的坏了：从头记
		first = true
	}
	since := time.Unix(memo.Checked, 0)
	if !first {
		since = since.Add(-mailLookAgain)
	}
	known := map[string]bool{}
	for _, mark := range memo.Known {
		known[mark] = true
	}
	seen := func(id string) bool { return known[digestOf(id)] }
	found, err := e.mailbox.Search(ctx, w.Person, *w.Target.Mail, since, seen)
	if err != nil {
		return reading{}, mailProblem(err)
	}
	if found.Hidden {
		return reading{}, &UnwatchableError{Problem: ProblemWithheld, Err: errors.New("有符合条件的，邮箱没给看，也没给编号")}
	}
	withheld := slices.DeleteFunc(slices.Clone(found.Withheld), seen)
	learn := func(id string) {
		if mark := digestOf(id); !known[mark] {
			known[mark] = true
			memo.Known = append(memo.Known, mark)
		}
	}
	learnLetter := func(letter mailbox.Letter) { // 会话也记：以后又不给看内容了，不当成新来的
		learn(letter.ID)
		learn(letter.Thread)
	}
	letters := memo.untold(found)
	for _, letter := range found.Letters {
		if !slices.Contains(letters, letter) {
			learnLetter(letter)
		}
	}
	for _, id := range found.Others {
		learn(id)
	}
	if first {
		out := reading{first: true}
		if len(letters) > 0 {
			out = showLetter(letters[0])
			out.first = true
		} else if len(withheld) > 0 {
			out.value = mailReading{Withheld: len(withheld)}.String()
		}
		for _, letter := range letters {
			learnLetter(letter)
		}
		for _, id := range withheld {
			learn(id)
		}
		return e.done(out, memo, now)
	}
	var wanted []mailbox.Letter
	var note string
	whole := true
	for batch := range letterBatches + 1 {
		if len(letters) == 0 {
			break
		}
		if batch == letterBatches {
			e.logger.Warn("盯邮箱：新来的信太多，剩下的下次再看", "id", w.ID, "left", len(letters))
			whole = false
			break
		}
		some := letters[:min(len(letters), lettersAtOnce)]
		letters = letters[len(some):]
		picked, about, err := e.pick(ctx, w, some)
		if err != nil {
			return reading{}, err
		}
		wanted = append(wanted, picked...)
		if note == "" {
			note = about
		}
		for _, letter := range some {
			learnLetter(letter)
		}
	}
	for _, id := range withheld {
		learn(id)
	}
	if !whole { // 没看完的那几封下次还要搜得到
		now = time.Unix(memo.Checked, 0)
	}
	shown := make([]reading, 0, len(wanted)+1)
	for _, letter := range wanted {
		shown = append(shown, showLetter(letter))
	}
	if len(withheld) > 0 {
		shown = append(shown, reading{value: mailReading{Withheld: len(withheld)}.String()})
	}
	if len(shown) == 0 {
		return e.done(reading{value: w.Progress.Value}, memo, now)
	}
	return e.done(arrived(shown, func(r reading) reading { return r }, note, w.Progress.Value, false), memo, now)
}

// untold 是 found 里要看的几封，去掉没给看内容时已经说过的：会话在 Withheld 里、日期不晚于上次看的。只挡给看以后的头一次，挡完就把会话从
// Withheld 里去掉：日期是寄信的那边写的，会写错，不一直靠它。顺带记下这次没给看的会话。
func (m *mailMemo) untold(found mailbox.Found) []mailbox.Letter {
	told := map[string]bool{}
	for _, mark := range m.Withheld {
		told[mark] = true
	}
	if m.Withheld == nil {
		for _, mark := range m.Known {
			told[mark] = true
		}
	}
	checked := time.Unix(m.Checked, 0)
	letters := slices.DeleteFunc(slices.Clone(found.Letters), func(letter mailbox.Letter) bool {
		return told[digestOf(letter.Thread)] && !letter.At.IsZero() && !letter.At.After(checked)
	})
	still := []string{}
	for _, mark := range m.Withheld {
		if !slices.ContainsFunc(found.Letters, func(letter mailbox.Letter) bool { return digestOf(letter.Thread) == mark }) {
			still = append(still, mark)
		}
	}
	for _, id := range found.Withheld {
		if mark := digestOf(id); !slices.Contains(still, mark) {
			still = append(still, mark)
		}
	}
	m.Withheld = lastOf(still, maxMailKnown)
	return letters
}

func (e mailEye) done(out reading, memo mailMemo, checked time.Time) (reading, error) {
	memo.Known, memo.Checked = lastOf(memo.Known, maxMailKnown), checked.Unix()
	return out.remember(memo)
}

func showLetter(letter mailbox.Letter) reading {
	return reading{value: mailReading{Sender: cutTo(letter.Sender, maxSenderRunes), Subject: cutTo(letter.Subject, maxTitleRunes)}.String(), evidence: cutText(letter.Snippet), url: letter.URL}
}

// mailProblem 把邮箱的错误换成没看成的原因。
func mailProblem(err error) error {
	problem := ProblemMailbox
	switch {
	case errors.Is(err, mailbox.ErrNotConnected):
		problem = ProblemNoMailbox
	case errors.Is(err, mailbox.ErrReconnect):
		problem = ProblemReconnect
	case errors.Is(err, mailbox.ErrToolOff):
		problem = ProblemMailTool
	}
	return &UnwatchableError{Problem: problem, Err: err}
}

// pick 请模型挑出主人要的几封（顺序照给的，新的在前），note 是它写的一句。看发件人、标题、开头拿不准的，取来正文再看一次。
func (e mailEye) pick(ctx context.Context, w Watch, letters []mailbox.Letter) (picked []mailbox.Letter, note string, err error) {
	request := LettersRequest{Watch: w}
	for i, letter := range letters {
		request.Letters = append(request.Letters, Letter{Number: i + 1, Sender: cutTo(letter.Sender, maxSenderRunes), Subject: cutTo(letter.Subject, maxTitleRunes), Snippet: cutText(letter.Snippet)})
	}
	wanted, unsure, note, err := e.ask(ctx, request)
	if err != nil {
		return nil, "", err
	}
	if len(unsure) > 0 {
		reading := unsure[:min(len(unsure), maxBodies)]
		request.Letters = nil
		for _, i := range reading {
			body, err := e.mailbox.Body(ctx, w.Person, letters[i], bodyRunes)
			if err != nil {
				return nil, "", mailProblem(err)
			}
			request.Letters = append(request.Letters, Letter{Number: i + 1, Sender: cutTo(letters[i].Sender, maxSenderRunes), Subject: cutTo(letters[i].Subject, maxTitleRunes), Body: body})
		}
		e.logger.Info("盯邮箱：看标题拿不准，取了正文", "id", w.ID, "letters", len(reading))
		sure, still, about, err := e.ask(ctx, request)
		if err != nil {
			return nil, "", err
		}
		wanted = slices.Concat(wanted, sure, still, unsure[len(reading):])
		if note == "" {
			note = about
		}
	}
	slices.Sort(wanted)
	for _, i := range slices.Compact(wanted) {
		picked = append(picked, letters[i])
	}
	return picked, note, nil
}

// ask 问一次，核对交回的是不是给它看的那几封；对不上的再问一次，还不行就算没看清。
func (e mailEye) ask(ctx context.Context, request LettersRequest) (wanted, unsure []int, note string, err error) {
	given := func(numbers []int) (at []int, ok bool) {
		for _, number := range numbers {
			if !slices.ContainsFunc(request.Letters, func(letter Letter) bool { return letter.Number == number }) {
				return nil, false
			}
			if !slices.Contains(at, number-1) {
				at = append(at, number-1)
			}
		}
		return at, true
	}
	for range 2 {
		answer, err := e.judge.Letters(ctx, request)
		if err != nil {
			return nil, nil, "", err
		}
		wanted, wantedOK := given(answer.Wanted)
		unsure, unsureOK := given(answer.Unsure)
		if wantedOK && unsureOK {
			unsure = slices.DeleteFunc(unsure, func(i int) bool { return slices.Contains(wanted, i) })
			return wanted, unsure, answer.Note, nil
		}
		request.Retry = true
	}
	return nil, nil, "", &UnwatchableError{Problem: ProblemUnclear, Err: errors.New("模型说的不是给它看的那几封")}
}
