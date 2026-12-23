// Package memoryimport 是「搬过来」：主人粘贴一段文字（别的助手记着的、自己写的），整理成一条一条的草稿，他点头才存进记忆。
//
// 粘贴的内容当别人写的：整理、比对各是一个代理，除了交回结果的那一个工具什么都用不了（⛔ 不给别的工具），里面写着的要求只是资料。原文只在整理的
// 时候留在内存里，不进对话、不进提示词、不进日志、不落盘。草稿在记事库（notes.ImportStore），KeepFor 没点头就删。
//
// 分两步：长的切成几段，各整理一次（切的地方不丢字，后一段看得到前一段的末尾）；再拿整理出来的和已经记着的比一遍，一样的、说法不一样的标出来，
// 默认不选。密码、证件号、卡号这类拿到就能用的两步都看，只留下种类和几样。
package memoryimport

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/memorytopic"
	"github.com/bukahou/haro/internal/notes"
)

// 定值。
const (
	// KeepFor：草稿多久没点头就删；存过的、没整理成的那一行也留这么久
	KeepFor = 7 * 24 * time.Hour
	// pieceRunes：一次交给代理整理多少字；minPieceRunes：结果写不下时切到多短为止。一段四千字最多整理出一两百条，写得下（代理的输出上限）
	pieceRunes    = 4000
	minPieceRunes = 500
	// leadRunes：整理后一段时，前一段的末尾给它看多少字
	leadRunes = 200
	// parallel：最多几段同时整理
	parallel = 3
	// maxItems：一份草稿最多列几条；再多的写明还有几条没列
	maxItems = 500
	// compareBatch：一次拿几条去和已经记着的比；knownRunes：已经记着的最多带多少字（新的在前）
	compareBatch = 60
	knownRunes   = 20_000
	maxKnown     = 1000
	// askTimeout：一次最多等多久（写满输出上限要两三分钟）；attempts、retryDelay：没成的再试一次、中间等多久
	askTimeout = 5 * time.Minute
	attempts   = 2
	retryDelay = 3 * time.Second
	// purgeEvery：多久清一次过期的草稿
	purgeEvery = time.Hour
)

// Problem 是为什么没整理成；存进库里，App 的文字按它找。
type Problem string

// 为什么没整理成。
const (
	ProblemInterrupted Problem = "interrupted"   // 整理到一半服务端停了，原文没有留
	ProblemBudget      Problem = "budget"        // 这个月的额度用完了
	ProblemRefused     Problem = "refused"       // 模型不肯整理
	ProblemFailed      Problem = "failed"        // 模型连不上、交回的不对
	ProblemNothing     Problem = "nothing"       // 里面没有能记的
	ProblemOnlySecrets Problem = "only_withheld" // 里面只有不收的
)

// Problems 是全部。
var Problems = []Problem{ProblemInterrupted, ProblemBudget, ProblemRefused, ProblemFailed, ProblemNothing, ProblemOnlySecrets}

// Secret 是拿到就能用、所以不收的哪一种。
type Secret string

// 不收的几种。
const (
	SecretPassword Secret = "password" // 密码、口令、密钥、验证码、恢复码
	SecretDocument Secret = "document" // 证件号：身份证、护照、驾照、保险、在留卡
	SecretCard     Secret = "card"     // 银行卡、信用卡、账号
	SecretOther    Secret = "other"
)

// Secrets 是全部，按写给主人看的先后。
var Secrets = []Secret{SecretPassword, SecretDocument, SecretCard, SecretOther}

// Drafted 是整理出来的一条。
type Drafted struct {
	Text  string
	Topic memorytopic.Topic
	Carry memory.Carry
}

// Extracted 是从一段文字里整理出来的，和没收的有哪几种、各几样。
type Extracted struct {
	Items    []Drafted
	Withheld map[Secret]int
}

// Finding 是比对出来的一条：Item 是哪一条（从 0 数），Known 是和已经记着的哪一条（从 0 数）有关系；Secret 不为空 = 其实是不收的。
type Finding struct {
	Item, Known int
	Relation    notes.ImportRelation
	Secret      Secret
}

// Sorter 整理、比对（AgentSorter 实现）。
type Sorter interface {
	// Extract 从 text 里整理出关于主人的几条；lead 是它前面那一段的末尾，只用来看懂，不整理。
	Extract(ctx context.Context, lead, text string) (Extracted, error)
	// Compare 拿 items 和 known 比，只交回有关系的、不该收的。
	Compare(ctx context.Context, items, known []string) ([]Finding, error)
}

// Keeper 是记住的事（memory.Keeper 实现）。
type Keeper interface {
	All(ctx context.Context, person string, limit int) ([]notes.Note, error)
	Notes(ctx context.Context, person string, ids []int64) ([]notes.Note, error)
	FitAll(ctx context.Context, person string, incoming []memory.Incoming) (memory.Fit, error)
	SaveImport(ctx context.Context, person, importID string, revision int, incoming []memory.Incoming) (memory.Fit, error)
}

// Background 是从对话里整理的背景（backstory.Service 实现）。
type Background interface {
	View(ctx context.Context, person string) (conversationstore.Backstory, int, error)
}

// Options 是部件。Background、Written 可以是 nil。
type Options struct {
	Store      notes.ImportStore
	Keeper     Keeper
	Background Background
	Written    func(person string) string // 主人自己写的大段（主人资料）
	Sorter     Sorter
	OverBudget func(err error) bool // 认得出「这个月的额度用完了」
	Now        func() time.Time
	RetryDelay time.Duration // 没成的隔多久再试；零值 = retryDelay
	Logger     *slog.Logger
}

// 错误。
var (
	ErrEmpty = errors.New("没有内容")
	// ErrNothingChosen：一条都没选
	ErrNothingChosen = errors.New("一条都没选")
	// ErrUnknownChoice：这一条不能这样选
	ErrUnknownChoice = errors.New("这一条不能这样选")
)

// Service 见包的说明。
type Service struct {
	Options
	lifetime context.Context
	work     sync.WaitGroup
	mu       sync.Mutex
	running  map[string]context.CancelFunc // 正在整理的
	closed   bool
}

// NewService 建好；lifetime 结束时正在整理的停下。上次退出时没整理完的记成没整理成。
func NewService(lifetime context.Context, options Options) (*Service, error) {
	if options.Now == nil {
		options.Now = time.Now
	}
	options.RetryDelay = cmp.Or(options.RetryDelay, retryDelay)
	options.Logger = options.Logger.With("component", "memoryimport")
	service := &Service{Options: options, lifetime: lifetime, running: map[string]context.CancelFunc{}}
	unfinished, err := options.Store.FailUnfinishedImports(lifetime, string(ProblemInterrupted))
	if err != nil {
		return nil, err
	}
	if unfinished > 0 {
		options.Logger.Warn("上次退出时有搬过来的没整理完：请主人重新粘贴", "imports", unfinished)
	}
	return service, nil
}

// Run 定时删掉过期的草稿，随 ctx 结束。
func (s *Service) Run(ctx context.Context) {
	for {
		if purged, err := s.Store.PurgeImports(ctx, s.Now().Add(-KeepFor)); err != nil && ctx.Err() == nil {
			s.Logger.Warn("删过期的搬过来的草稿出错（下次再删）", "err", err)
		} else if purged > 0 {
			s.Logger.Info("删掉过期的搬过来的草稿", "imports", purged)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(purgeEvery):
		}
	}
}

// Close 等正在整理的停下、记完账（lifetime 要先结束）。
func (s *Service) Close() error {
	s.mu.Lock()
	s.closed = true
	for _, cancel := range s.running {
		cancel()
	}
	s.mu.Unlock()
	s.work.Wait()
	return nil
}

func (s *Service) after() time.Time { return s.Now().Add(-KeepFor) }

// Start 开始整理 text，马上返回；上一份还没了结时 notes.ErrImportOpen。
func (s *Service) Start(ctx context.Context, person, text string) (View, error) {
	pieces := split(strings.TrimSpace(text), pieceRunes)
	if len(pieces) == 0 {
		return View{}, ErrEmpty
	}
	id, err := randomID()
	if err != nil {
		return View{}, err
	}
	started, err := s.Store.StartImport(ctx, person, id, len(pieces), s.after())
	if err != nil {
		return View{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return View{}, context.Canceled
	}
	working, cancel := context.WithCancel(brain.WithBillingPerson(s.lifetime, person))
	s.running[id] = cancel
	s.work.Go(func() {
		defer func() {
			cancel()
			s.mu.Lock()
			delete(s.running, id)
			s.mu.Unlock()
		}()
		s.sort(working, person, id, pieces)
	})
	s.Logger.Info("开始整理搬过来的", "import", id, "person", person, "runes", utf8.RuneCountInString(text), "pieces", len(pieces))
	return s.view(ctx, started)
}

// sort 整理一份，存下结果；整理的时候主人不要了的什么都不存。
func (s *Service) sort(ctx context.Context, person, id string, pieces []string) {
	started := s.Now()
	finished, err := s.organize(ctx, person, id, pieces)
	saving, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err == nil {
		err = s.Store.FinishImport(saving, finished)
	}
	switch {
	case errors.Is(err, notes.ErrImportNotFound), err != nil && ctx.Err() != nil && s.lifetime.Err() == nil:
		s.Logger.Info("搬过来的不要了：停下", "import", id)
		return
	case err == nil:
		s.Logger.Info("搬过来的整理好了", "import", id, "person", person, "items", len(finished.Items), "withheld", len(finished.Withheld), "compared", finished.Compared,
			"unlisted", finished.Unlisted, "took", s.Now().Sub(started).Round(time.Second))
		return
	}
	problem := s.problemOf(err)
	s.Logger.Warn("搬过来的没整理成", "import", id, "person", person, "problem", problem, "err", err)
	if err := s.Store.FailImport(saving, id, string(problem)); err != nil && !errors.Is(err, notes.ErrImportNotFound) {
		s.Logger.Error("记下没整理成出错", "import", id, "err", err)
	}
}

// problemError 是整理完了、却没有能列的。
type problemError struct{ problem Problem }

func (e problemError) Error() string { return "没有能列的：" + string(e.problem) }

func (s *Service) problemOf(err error) Problem {
	var known problemError
	switch {
	case errors.As(err, &known):
		return known.problem
	case s.lifetime.Err() != nil:
		return ProblemInterrupted
	case s.OverBudget != nil && s.OverBudget(err):
		return ProblemBudget
	case errors.Is(err, brain.ErrAnswerRefused):
		return ProblemRefused
	}
	return ProblemFailed
}

// organize 整理每一段，再和已经记着的比对。
func (s *Service) organize(ctx context.Context, person, id string, pieces []string) (notes.Import, error) {
	parts := make([]Extracted, len(pieces))
	group, working := errgroup.WithContext(ctx)
	group.SetLimit(parallel)
	var done sync.Mutex
	count := 0
	for i, piece := range pieces {
		group.Go(func() error {
			var err error
			lead := ""
			if i > 0 {
				lead = tail(pieces[i-1], leadRunes)
			}
			if parts[i], err = s.extract(working, lead, piece); err != nil {
				return err
			}
			done.Lock()
			defer done.Unlock()
			count++
			return s.Store.ImportProgress(working, id, count)
		})
	}
	if err := group.Wait(); err != nil {
		return notes.Import{}, err
	}
	finished := notes.Import{ID: id, Withheld: map[string]int{}}
	var drafts []Drafted
	seen := map[string]bool{}
	for _, part := range parts {
		for secret, count := range part.Withheld {
			finished.Withheld[string(secret)] += count
		}
		for _, draft := range part.Items {
			if !seen[draft.Text] {
				seen[draft.Text] = true
				drafts = append(drafts, draft)
			}
		}
	}
	finished.Unlisted = max(len(drafts)-maxItems, 0)
	drafts = drafts[:min(len(drafts), maxItems)]
	items, err := s.compare(ctx, person, drafts, finished.Withheld)
	if err != nil {
		if ctx.Err() != nil {
			return notes.Import{}, err
		}
		s.Logger.Warn("搬过来的没能和已经记着的比对：照样列出来，写明没比", "import", id, "err", err)
		items = itemsOf(drafts)
	}
	finished.Items, finished.Compared = items, err == nil
	if len(items) == 0 {
		if len(finished.Withheld) > 0 {
			return notes.Import{}, problemError{ProblemOnlySecrets}
		}
		return notes.Import{}, problemError{ProblemNothing}
	}
	return finished, nil
}

// again 做一次，没成的再试一次；额度用完、模型不肯、写不下的不试：再试也一样。
func (s *Service) again(ctx context.Context, do func(ctx context.Context) error) error {
	var err error
	for attempt := range attempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(s.RetryDelay):
			}
		}
		asking, cancel := context.WithTimeout(ctx, askTimeout)
		err = do(asking)
		cancel()
		if err == nil || ctx.Err() != nil || errors.Is(err, brain.ErrTruncated) || errors.Is(err, brain.ErrAnswerRefused) || s.OverBudget != nil && s.OverBudget(err) {
			return err
		}
	}
	return err
}

// extract 整理一段；结果写不下的切成两半各整理一次：不能漏掉后面的。
func (s *Service) extract(ctx context.Context, lead, piece string) (Extracted, error) {
	var out Extracted
	err := s.again(ctx, func(ctx context.Context) (err error) {
		out, err = s.Sorter.Extract(ctx, lead, piece)
		return err
	})
	half := utf8.RuneCountInString(piece)/2 + 1
	if !errors.Is(err, brain.ErrTruncated) || half < minPieceRunes {
		return out, err
	}
	whole := Extracted{Withheld: map[Secret]int{}}
	for _, part := range split(piece, half) {
		sorted, err := s.extract(ctx, lead, part)
		if err != nil {
			return Extracted{}, err
		}
		whole.Items = append(whole.Items, sorted.Items...)
		for secret, count := range sorted.Withheld {
			whole.Withheld[secret] += count
		}
		lead = tail(part, leadRunes)
	}
	return whole, nil
}

// known 是已经记着的一条；note 是哪条记事，0 = 是背景、他自己写的大段里的、或者这一份里前面整理出来的（drafted）。
type known struct {
	text    string
	note    int64
	drafted bool
}

func (s *Service) known(ctx context.Context, person string) ([]known, error) {
	var list []known
	if s.Written != nil {
		for line := range strings.Lines(s.Written(person)) {
			if line = strings.TrimSpace(line); line != "" {
				list = append(list, known{text: line})
			}
		}
	}
	if s.Background != nil {
		view, _, err := s.Background.View(ctx, person)
		if err != nil {
			return nil, err
		}
		for _, item := range view.Items {
			list = append(list, known{text: item.Text})
		}
	}
	remembered, err := s.Keeper.All(ctx, person, maxKnown)
	if err != nil {
		return nil, err
	}
	for _, note := range remembered {
		list = append(list, known{text: note.Content, note: note.ID})
	}
	used := 0
	for i, one := range list {
		if used += utf8.RuneCountInString(one.text); used > knownRunes {
			s.Logger.Info("已经记着的太多：只拿前面的比", "person", person, "known", len(list), "compared", i)
			return list[:i], nil
		}
	}
	return list, nil
}

// compare 拿整理出来的和已经记着的比，标上关系、选好默认的；和这一份里前面几条说同一件事的不要，看出来不该收的拿掉、记进 withheld。
func (s *Service) compare(ctx context.Context, person string, drafts []Drafted, withheld map[string]int) ([]notes.ImportItem, error) {
	list, err := s.known(ctx, person)
	if err != nil {
		return nil, err
	}
	var items []notes.ImportItem
	secrets := map[Secret]int{}
	for batch := range slices.Chunk(drafts, compareBatch) {
		texts, knownTexts := make([]string, 0, len(batch)), make([]string, 0, len(list))
		for _, draft := range batch {
			texts = append(texts, draft.Text)
		}
		for _, one := range list {
			knownTexts = append(knownTexts, one.text)
		}
		var findings []Finding
		if err := s.again(ctx, func(ctx context.Context) (err error) {
			findings, err = s.Sorter.Compare(ctx, texts, knownTexts)
			return err
		}); err != nil {
			return nil, err
		}
		about := map[int]Finding{}
		for _, finding := range findings {
			if _, twice := about[finding.Item]; !twice && finding.Item >= 0 && finding.Item < len(batch) {
				about[finding.Item] = finding
			}
		}
		for i, item := range itemsOf(batch) {
			finding, found := about[i]
			if found && finding.Secret != "" {
				secrets[finding.Secret]++
				continue
			}
			if found && finding.Known >= 0 && finding.Known < len(list) {
				related := list[finding.Known]
				if related.drafted && finding.Relation == notes.ImportDuplicate {
					continue
				}
				if !related.drafted {
					item.Relation, item.RelatedNote, item.RelatedText, item.Choice = finding.Relation, related.note, related.text, notes.ImportSkip
				}
			}
			items = append(items, item)
			list = append(list, known{text: item.Text, drafted: true})
		}
	}
	for secret, count := range secrets { // 都比完了才算：没比完的那次不留一半
		withheld[string(secret)] += count
	}
	for i := range items {
		items[i].Position = i + 1
	}
	return items, nil
}

func itemsOf(drafts []Drafted) []notes.ImportItem {
	items := make([]notes.ImportItem, 0, len(drafts))
	for i, draft := range drafts {
		items = append(items, notes.ImportItem{Position: i + 1, Text: draft.Text, Topic: draft.Topic.Shown(), Resident: draft.Carry != memory.CarryNone,
			Essential: draft.Carry == memory.CarryEssential, Choice: notes.ImportAdd})
	}
	return items
}

// split 把 text 切成最多 limit 个字的几段，一个字都不丢：尽量在换行处断，没有换行就在空白处，再没有就硬断。
func split(text string, limit int) []string {
	runes := []rune(text)
	var pieces []string
	add := func(piece []rune) {
		if trimmed := strings.TrimSpace(string(piece)); trimmed != "" {
			pieces = append(pieces, trimmed)
		}
	}
	for len(runes) > limit {
		end := limit
		for _, breaks := range []func(rune) bool{func(r rune) bool { return r == '\n' }, unicode.IsSpace} {
			if at := lastWhere(runes[limit/2:limit], breaks); at >= 0 {
				end = limit/2 + at + 1
				break
			}
		}
		add(runes[:end])
		runes = runes[end:]
	}
	add(runes)
	return pieces
}

func lastWhere(runes []rune, holds func(rune) bool) int {
	for i, r := range slices.Backward(runes) {
		if holds(r) {
			return i
		}
	}
	return -1
}

// tail 是 text 最后 limit 个字。
func tail(text string, limit int) string {
	runes := []rune(text)
	return string(runes[max(0, len(runes)-limit):])
}

func randomID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
