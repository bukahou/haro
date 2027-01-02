package expenses

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/embedding"
	"github.com/bukahou/haro/internal/fieldissue"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/vectorindex"
)

// Images 存、取、删原图（attachments.Files 实现）。
type Images interface {
	Write(id string, data []byte) error
	Read(id string) ([]byte, error)
	Remove(id string) error
}

// Service 是记账。
type Service struct {
	// changing：改账、改图都是先读、改好再整个写回，一个接一个来，免得同时改的盖掉对方
	changing sync.Mutex
	log      *changes.Log // 改动记录，和账目在同一个库

	lifetime context.Context // 后台解析跟着它停
	work     sync.WaitGroup  // 正在跑的后台解析、补向量（Wait 等它们）
	store    *Store
	images   Images
	parser   Parser
	location *time.Location // 按月汇总的「月」按哪个时区
	now      func() time.Time
	// pruneAfter、keepDeleted 见 Options
	pruneAfter  time.Duration
	keepDeleted time.Duration
	logger      *slog.Logger
	slots       chan struct{} // 同时解析几张
	matcher     Matcher       // 见 Options.Matcher
	// storeRetries 是存解析结果没存进去时各隔多久再试（见 storeRetries）
	storeRetries []time.Duration
	// 在后台解析的小票：编号 → 那一次的 revision 和取消。改了图要重新读时先取消上一次（只按最后一次的图读）
	parseMu sync.Mutex
	parses  map[string]parseRun
	// 按意思找（见 meaning.go）：embedder 为 nil 时只按文字找
	embedder Embedder
	index    *vectorindex.Index[vectorKey]
	wake     chan struct{}
	failing  atomic.Bool // 嵌入服务正连不上（开始失败、恢复时各记一条日志）
	batches  embedding.Batches
}

// Options 是记账的部件。
type Options struct {
	Store    *Store
	Images   Images
	Parser   Parser
	Location *time.Location // nil = time.Local
	Now      func() time.Time
	Logger   *slog.Logger
	Embedder Embedder // nil = 没配嵌入服务：搜账目只按文字找
	// Matcher 认小票和先前记过的哪一笔是同一次消费；nil = 不认，有像的就留给主人
	Matcher Matcher
	// PruneAfter：Run 之后隔多久才第一次清到期的（小票、删掉的账目；系统时间看着不对时先等一等）；零值 = 马上
	PruneAfter time.Duration
	// KeepDeleted：删掉的账目、从账目里去掉的图留多久再彻底删，这期间能找回；零值 = 一直留着
	KeepDeleted time.Duration
}

// NewService 建记账；后台解析随 lifetime 停。
func NewService(lifetime context.Context, opts Options) *Service {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	subject := changes.Subject[expenseState](expenseSubject{keepDeleted: opts.KeepDeleted, now: now})
	service := &Service{keepDeleted: opts.KeepDeleted, lifetime: lifetime, store: opts.Store, images: opts.Images, parser: opts.Parser, location: cmp.Or(opts.Location, time.Local),
		now: now, matcher: opts.Matcher, storeRetries: storeRetries, pruneAfter: opts.PruneAfter, logger: opts.Logger.With("component", "expenses"), slots: make(chan struct{}, parseConcurrency),
		embedder: opts.Embedder, index: newVectorIndex(), wake: make(chan struct{}, 1), parses: map[string]parseRun{}}
	service.log = changes.NewLog(opts.Store.db, now, []changes.Kind{changes.KindExpense, changes.KindFixedCost}, changes.Register(expenseItem, subject),
		changes.Register(fixedItem, changes.Subject[fixedState](fixedSubject{service})))
	return service
}

// Wait 等后台的解析、补向量停下（它们随 lifetime 停）：之后才能关账目的库、账本。
func (s *Service) Wait() { s.work.Wait() }

// SearchesByMeaning 表示搜账目时也按意思找（配了嵌入服务）。
func (s *Service) SearchesByMeaning() bool { return s.embedder != nil }

// Run 先把服务端重启时还没解析完的小票接着解析，之后每天清一次到期的（见 Prune）；配了嵌入服务时后台补账目的向量。ctx 结束时返回。
func (s *Service) Run(ctx context.Context) {
	if s.embedder != nil {
		s.work.Go(func() { s.runIndex(ctx) })
	}
	pending, err := s.store.parsingReceipts(ctx)
	if err != nil {
		s.logger.Error("读没解析完的小票出错", "err", err)
	}
	for _, receipt := range pending {
		s.work.Go(func() { s.parse(receipt) })
	}
	if len(pending) > 0 {
		s.logger.Info("接着解析服务端重启前没解析完的小票", "receipts", len(pending))
	}
	hold := time.NewTimer(s.pruneAfter)
	defer hold.Stop()
	select {
	case <-ctx.Done():
		return
	case <-hold.C:
	}
	ticker := time.NewTicker(pruneEvery)
	defer ticker.Stop()
	for {
		if err := s.Prune(ctx); err != nil {
			s.logger.Error("清到期的小票、账目出错（明天再试）", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Prune 清到期的，一处出错不耽误另一处：
// 小票 —— 交上来 ReceiptRetention 以后还没入账的连原图一起删；入了账的跟着账目，账目彻底删了才删。
// 账目 —— 删掉满 keepDeleted 的连原图、改动记录里的内容一起彻底删；从账目里去掉满 keepDeleted 的图删文件。
// 固定支出 —— 答过很久的几次、照着的账都删了的规律。
func (s *Service) Prune(ctx context.Context) error {
	return errors.Join(s.pruneReceipts(ctx), s.pruneDeleted(ctx), s.store.dropAnswered(ctx, s.today().AddDate(0, 0, -answeredKept)), s.dropStaleHabits(ctx))
}

func (s *Service) pruneReceipts(ctx context.Context) error {
	dropped, images, err := s.store.dropStaleReceipts(ctx, s.now().Add(-ReceiptRetention))
	if err != nil {
		return err
	}
	s.removeImages(images, "过期的小票", "")
	if dropped > 0 {
		s.logger.Info("清掉过期的小票", "receipts", dropped, "images", len(images))
	}
	return nil
}

func (s *Service) pruneDeleted(ctx context.Context) error {
	if s.keepDeleted <= 0 {
		return nil
	}
	s.changing.Lock() // 和撤销、改图排开：正在放回去的图不能在这时候删掉文件
	defer s.changing.Unlock()
	before := s.now().Add(-s.keepDeleted)
	purged, err := s.store.purgeDeleted(ctx, before)
	if err != nil {
		return err
	}
	images, err := s.store.expiredImages(ctx, before)
	if err != nil {
		return err
	}
	var failed []error
	for _, id := range images {
		err := s.images.Remove(id)
		if err == nil { // 文件删了才去掉记录：没删成的下次再删
			err = s.store.forgetImage(ctx, id)
		}
		if err != nil {
			failed = append(failed, fmt.Errorf("删图 %s: %w", id, err))
		}
	}
	if purged > 0 || len(images) > 0 {
		s.logger.Info("彻底删掉到期的账目、去掉的图", "expenses", purged, "images", len(images)-len(failed), "failed_images", len(failed))
	}
	return errors.Join(failed...)
}

// Upload 交一笔：1–MaxImages 张图（JPEG / PNG / WebP，按顺序：一张长小票分几段拍、小票加刷卡单……），整理好以后同 File。
func (s *Service) Upload(ctx context.Context, person string, images [][]byte, hint Hint) (receipt Receipt, again bool, err error) {
	if err := s.checkHandIn(ctx, person, len(images), hint); err != nil {
		return Receipt{}, false, err
	}
	pictures, err := s.normalizeImages(images)
	if err != nil {
		return Receipt{}, false, err
	}
	return s.File(ctx, person, pictures, hint)
}

// File 交一笔：几张整理好的图（attachments.Normalize，例如对话里发的），存下来，在后台把几张一起读成一份草稿，返回小票（状态 parsing）；
// 读得准的读完直接入账（settle）。同样的几张图以前交过、那张小票还在时，again 为 true、给的是那一张，不另记：没读成的重新读，
// 入了账、那笔账又删掉了的才另交一张。
func (s *Service) File(ctx context.Context, person string, pictures []attachments.Picture, hint Hint) (receipt Receipt, again bool, err error) {
	if err := s.checkHandIn(ctx, person, len(pictures), hint); err != nil {
		return Receipt{}, false, err
	}
	s.changing.Lock() // 同时交两次的，后一次要看得到前一次
	defer s.changing.Unlock()
	if receipt, again, err = s.handedInBefore(ctx, person, pictures, hint); err != nil || again {
		return receipt, again, err
	}
	id, err := randomID()
	if err != nil {
		return Receipt{}, false, err
	}
	stored, err := s.storePictures(pictures)
	if err != nil {
		return Receipt{}, false, err
	}
	now := s.now().UTC().Truncate(time.Second)
	receipt = Receipt{ID: id, Person: person, Images: stored.ids, PhotoTimes: stored.times, PhotoDigests: stored.digests, CategoryHint: hint.Category,
		NoteHint: strings.TrimSpace(hint.Note), Language: hint.Language, Status: StatusParsing, CreatedAt: now, UpdatedAt: now}
	if err := s.store.insertReceipt(ctx, receipt); err != nil {
		s.removeImages(stored.ids, "没存成的小票", id)
		return Receipt{}, false, err
	}
	s.work.Go(func() { s.parse(receipt) })
	return receipt, false, nil
}

// handedInBefore 看同样的几张图是不是交过、那张小票还算数；没读成的当场重新读。调用方持有 s.changing。
func (s *Service) handedInBefore(ctx context.Context, person string, pictures []attachments.Picture, hint Hint) (Receipt, bool, error) {
	digests := make([]string, 0, len(pictures))
	for _, picture := range pictures {
		digests = append(digests, digestOf(picture))
	}
	receipt, err := s.store.receiptWithPhotos(ctx, person, digests)
	if errors.Is(err, ErrNotFound) {
		return Receipt{}, false, nil
	}
	if err != nil {
		return Receipt{}, false, err
	}
	switch receipt.Status {
	case StatusConfirmed:
		if _, err := s.Expense(ctx, person, receipt.ExpenseID); errors.Is(err, ErrNotFound) {
			return Receipt{}, false, nil
		} else if err != nil {
			return Receipt{}, false, err
		}
	case StatusFailed:
		receipt.CategoryHint = cmp.Or(hint.Category, receipt.CategoryHint)
		receipt.NoteHint = cmp.Or(strings.TrimSpace(hint.Note), receipt.NoteHint)
		receipt, err = s.reparse(ctx, receipt, receipt.Images)
	}
	s.logger.Info("同样的几张图交过了：给原来那张小票", "receipt", receipt.ID, "status", receipt.Status, "err", err)
	return receipt, err == nil, err
}

// checkHandIn 核对交的一笔收不收：几张图、分类、说明，在解析的是不是太多了。
func (s *Service) checkHandIn(ctx context.Context, person string, images int, hint Hint) error {
	if images == 0 || images > MaxImages {
		return fieldissue.InBody(ErrInvalid, "maxItems", map[string]string{"limit": strconv.Itoa(MaxImages)},
			fmt.Sprintf("一笔要 1 到 %d 张图", MaxImages), "images")
	}
	if hint.Category != "" {
		if ok, err := s.knownCategory(ctx, person, hint.Category); err != nil {
			return err
		} else if !ok {
			return fieldissue.InQuery(ErrInvalid, "category", "category", nil, "没有这个分类")
		}
	}
	if utf8.RuneCountInString(hint.Note) > MaxNoteRunes {
		return fieldissue.InQuery(ErrInvalid, "note", "maxLength", map[string]string{"limit": strconv.Itoa(MaxNoteRunes)},
			fmt.Sprintf("说明最多 %d 字", MaxNoteRunes))
	}
	if pending, err := s.store.pendingCount(ctx, person); err != nil {
		return err
	} else if pending >= MaxPending {
		return ErrTooMany
	}
	return nil
}

// parse 在后台把一张小票的几张图一起读成草稿，存下结果（读得准的直接入账，见 settle）。
// 同一张小票又改了图（又开始了一次）时这次取消、结果不存：只按最后一次的图读。
func (s *Service) parse(receipt Receipt) {
	superseded, stop := context.WithCancel(s.lifetime)
	defer stop()
	s.beginParse(receipt, stop)
	defer s.endParse(receipt)
	draft, failure, err := s.readReceipt(superseded, receipt)
	if superseded.Err() != nil { // 服务端在停：留着 parsing，重启后接着解析；又改了图：按新的那次读
		return
	}
	receipt.Status, receipt.Draft, receipt.UpdatedAt = StatusReady, draft, s.now().UTC().Truncate(time.Second)
	if failure != "" {
		receipt.Status, receipt.Failure = StatusFailed, failure
		s.logger.Warn("小票没解析成", "receipt", receipt.ID, "failure", failure, "err", err)
	} else {
		result, reason := draft.Reconciliation()
		s.logger.Info("小票解析好了", "receipt", receipt.ID, "items", len(draft.Items), "uncertain", draft.Uncertain,
			"reconciled", result, "reason", reason, "mismatches", len(draft.Mismatches), "remarks", len(draft.Remarks))
	}
	s.keepReading(superseded, receipt)
}

// readReceipt 读一张小票（同时最多 parseConcurrency 张）；没读成时 failure 是原因（错误码），err 是给日志的。
func (s *Service) readReceipt(ctx context.Context, receipt Receipt) (draft *Draft, failure string, err error) {
	select {
	case s.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, FailureUnavailable, ctx.Err()
	}
	defer func() { <-s.slots }()
	ctx, cancel := context.WithTimeout(ctx, parseTimeout)
	defer cancel()
	photos := make([]Photo, 0, len(receipt.Images))
	for _, id := range receipt.Images {
		image, err := s.images.Read(id)
		if err != nil {
			return nil, FailureUnreadable, err
		}
		photos = append(photos, Photo{JPEG: image, TakenAt: receipt.PhotoTimes[id]})
	}
	categories, err := s.Categories(ctx, receipt.Person)
	if err != nil {
		return nil, FailureUnavailable, err
	}
	hint := Hint{Category: receipt.CategoryHint, Note: receipt.NoteHint, Language: receipt.Language}
	read, err := s.parser.Parse(brain.WithBillingPerson(ctx, receipt.Person), photos, categories, hint)
	switch {
	case errors.Is(err, ErrUnreadable):
		return nil, FailureUnreadable, nil
	case err != nil:
		return nil, FailureUnavailable, err
	}
	read = reconcile(deriveAmount(read))
	return &read, "", nil
}

// 存结果没存进去时：先隔 storeRetries 各试一次（库一时忙、磁盘一时写不进，几秒到半分钟多半过去了）；还不成就标成失败，隔 failRetry 一直试到标上
// ——不能一直停在「在读」，那样主人作废不了、也不知道要重交。定值
var storeRetries = []time.Duration{0, time.Second, 5 * time.Second, 20 * time.Second}

const failRetry = 30 * time.Second

// keepReading 存下读的结果，没存进去就再试。小票这期间改了图、没有了（ErrState）时不用存。
func (s *Service) keepReading(ctx context.Context, receipt Receipt) {
	judged := &judgement{}
	for _, wait := range s.storeRetries {
		if !sleep(ctx, wait) {
			return
		}
		err := s.storeReading(ctx, receipt, judged)
		if err == nil || errors.Is(err, ErrState) {
			return
		}
		s.logger.Error("存小票的解析结果出错", "receipt", receipt.ID, "err", err)
	}
	receipt.Status, receipt.Draft, receipt.Matching, receipt.Failure = StatusFailed, nil, Matching{}, FailureUnavailable
	for {
		err := s.storeReading(ctx, receipt, judged)
		if err == nil || errors.Is(err, ErrState) {
			s.logger.Error("小票读好了却存不进去：标成没读成，要重交", "receipt", receipt.ID)
			return
		}
		s.logger.Error("小票标不成没读成（隔一会儿再试）", "receipt", receipt.ID, "err", err)
		if !sleep(ctx, failRetry) {
			return
		}
	}
}

func (s *Service) storeReading(ctx context.Context, receipt Receipt, judged *judgement) error {
	saving, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleAttempts*matchTimeout+10*time.Second) // 正在停的也存完；问模型的另有时限
	defer cancel()
	if receipt.Status == StatusReady {
		return s.settle(saving, ctx, receipt, judged)
	}
	return finishParse(saving, s.store.db, receipt)
}

// sleep 等 wait 这么久；ctx 先结束时返回 false。
func sleep(ctx context.Context, wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// OpenReceipts 是这个人还没入账的小票：在解析的、解析好了等确认的、没解析成的（新的在前）。
func (s *Service) OpenReceipts(ctx context.Context, person string) ([]Receipt, error) {
	return s.store.openReceipts(ctx, person)
}

// AwaitingReceipts 是在等这个人处理的小票有几张（见 Receipt.AwaitsOwner）。
func (s *Service) AwaitingReceipts(ctx context.Context, person string) (int, error) {
	return s.store.awaitingReceipts(ctx, person)
}

// Receipt 是这个人的一张小票。
func (s *Service) Receipt(ctx context.Context, person, id string) (Receipt, error) {
	receipt, err := s.store.receipt(ctx, id)
	if err != nil || receipt.Person != person {
		return Receipt{}, cmp.Or(err, ErrNotFound)
	}
	return receipt, nil
}

// ReceiptImage 是这个人一张小票的一张原图（JPEG）：imageID 为空时是第一张；入账了的小票，图在账目那边（ErrNotFound）。
func (s *Service) ReceiptImage(ctx context.Context, person, id, imageID string) ([]byte, error) {
	receipt, err := s.Receipt(ctx, person, id)
	if err != nil {
		return nil, err
	}
	return s.imageIn(receipt.Images, imageID)
}

// Discard 不要这张小票了（解析好了不想入账、或者解析失败了要重拍）：连原图一起删。还在解析、已经入账的不行（ErrState）。
func (s *Service) Discard(ctx context.Context, person, id string) error {
	receipt, err := s.Receipt(ctx, person, id)
	if err != nil {
		return err
	}
	if err := s.store.deleteReceipt(ctx, id); err != nil {
		return err
	}
	s.removeImages(receipt.Images, "作废的小票", id)
	return nil
}

// Create 手记一笔（没有小票）。
func (s *Service) Create(ctx context.Context, person string, draft Draft) (Expense, error) {
	expense, err := s.expenseOf(ctx, person, draft)
	if err != nil {
		return Expense{}, err
	}
	if err := s.record(ctx, person, changes.ActionCreated, expense.ID, func(tx *sql.Tx) error { return putExpense(ctx, tx, expense) }); err != nil {
		return Expense{}, err
	}
	s.poke()
	return expense, nil
}

// expenseOf 校验草稿、换成账目（金额精确解析；币种按 ISO 4217）。
func (s *Service) expenseOf(ctx context.Context, person string, draft Draft) (Expense, error) {
	return s.expenseWith(ctx, person, draft, "")
}

// expenseWith 同 expenseOf；current 是这笔账现在的分类：没换分类时，分类已经删掉了也照样能改别的。
func (s *Service) expenseWith(ctx context.Context, person string, draft Draft, current string) (Expense, error) {
	// invalid 是草稿里 pointer 那一项不对（rule 是违反的规则，message 是给模型、日志看的说明）
	invalid := func(rule string, values map[string]string, message string, pointer ...string) error {
		return fieldissue.InBody(ErrInvalid, rule, values, message, pointer...)
	}
	textLimit := map[string]string{"limit": strconv.Itoa(MaxTextRunes)}
	merchant := strings.TrimSpace(draft.Merchant)
	switch {
	case merchant == "":
		return Expense{}, invalid("required", nil, "要有店名", "merchant")
	case utf8.RuneCountInString(merchant) > MaxTextRunes:
		return Expense{}, invalid("maxLength", textLimit, fmt.Sprintf("店名最多 %d 字", MaxTextRunes), "merchant")
	case utf8.RuneCountInString(draft.PaymentMethod) > MaxTextRunes:
		return Expense{}, invalid("maxLength", textLimit, fmt.Sprintf("付款方式最多 %d 字", MaxTextRunes), "payment_method")
	case utf8.RuneCountInString(draft.Note) > MaxNoteRunes:
		return Expense{}, invalid("maxLength", map[string]string{"limit": strconv.Itoa(MaxNoteRunes)}, fmt.Sprintf("说明最多 %d 字", MaxNoteRunes), "note")
	case draft.SpentAt == nil:
		return Expense{}, invalid("required", nil, "要有消费的时间", "spent_at")
	case len(draft.Items) > MaxItems:
		return Expense{}, invalid("maxItems", map[string]string{"limit": strconv.Itoa(MaxItems)}, fmt.Sprintf("明细最多 %d 行", MaxItems), "items")
	}
	if _, err := money.ParseCurrency(draft.Currency); err != nil {
		return Expense{}, invalid("currency", nil, fmt.Sprintf("币种：%v", err), "currency")
	}
	total, err := money.ParseAmount(draft.Total, draft.Currency)
	if err != nil {
		return Expense{}, invalid("amount", nil, fmt.Sprintf("合计：%v", err), "total")
	}
	if draft.Category != "" && draft.Category != current {
		if ok, err := s.knownCategory(ctx, person, draft.Category); err != nil {
			return Expense{}, err
		} else if !ok {
			return Expense{}, invalid("category", nil, "没有这个分类", "category")
		}
	}
	now := s.now().UTC().Truncate(time.Second)
	id, err := randomID()
	if err != nil {
		return Expense{}, err
	}
	expense := Expense{ID: id, Person: person, Merchant: merchant, SpentAt: draft.SpentAt.UTC().Truncate(time.Second), Total: total,
		ItemsIncludeTax: draft.ItemsIncludeTax, PaymentMethod: strings.TrimSpace(draft.PaymentMethod), Category: draft.Category,
		Note: strings.TrimSpace(draft.Note), FromOutside: draft.FromOutside, CreatedAt: now, UpdatedAt: now}
	for field, text := range map[string]string{"subtotal": draft.Subtotal, "tax": draft.Tax} {
		if strings.TrimSpace(text) == "" {
			continue
		}
		amount, err := money.ParseAmount(text, total.Currency)
		if err != nil {
			return Expense{}, invalid("amount", nil, fmt.Sprintf("%s：%v", field, err), field)
		}
		if field == "subtotal" {
			expense.Subtotal = &amount
		} else {
			expense.Tax = &amount
		}
	}
	for i, row := range draft.Items {
		name, at := strings.TrimSpace(row.Name), strconv.Itoa(i)
		switch {
		case name == "":
			return Expense{}, invalid("required", nil, fmt.Sprintf("第 %d 行明细要有名称", i+1), "items", at, "name")
		case utf8.RuneCountInString(name) > MaxTextRunes:
			return Expense{}, invalid("maxLength", textLimit, fmt.Sprintf("第 %d 行明细的名称最多 %d 字", i+1, MaxTextRunes), "items", at, "name")
		}
		plain := strings.TrimSpace(row.PlainName)
		if utf8.RuneCountInString(plain) > MaxTextRunes {
			return Expense{}, invalid("maxLength", textLimit, fmt.Sprintf("第 %d 行明细的通俗名最多 %d 字", i+1, MaxTextRunes), "items", at, "plain_name")
		}
		if target := row.DiscountOf; target != nil && (*target < 0 || *target >= len(draft.Items) || *target == i) {
			return Expense{}, invalid("discount_of", nil, fmt.Sprintf("第 %d 行明细折的那一行不存在（要是别的一行的下标，从 0 数）", i+1),
				"items", at, "discount_of")
		}
		amount, err := money.ParseAmount(row.Amount, total.Currency)
		if err != nil {
			return Expense{}, invalid("amount", nil, fmt.Sprintf("第 %d 行明细的金额：%v", i+1, err), "items", at, "amount")
		}
		item := Item{Name: name, PlainName: plain, Amount: amount, Quantity: strings.TrimSpace(row.Quantity), TaxRate: strings.TrimSpace(row.TaxRate),
			DiscountOf: row.DiscountOf}
		if item.PlainName == name {
			item.PlainName = ""
		}
		if strings.TrimSpace(row.UnitPrice) != "" {
			if item.UnitPrice, err = money.ParseAmount(row.UnitPrice, total.Currency); err != nil {
				return Expense{}, invalid("amount", nil, fmt.Sprintf("第 %d 行明细的单价：%v", i+1, err), "items", at, "unit_price")
			}
		}
		for _, number := range []struct{ field, text string }{{"quantity", item.Quantity}, {"tax_rate", item.TaxRate}} {
			if number.text != "" {
				if _, err := money.ParseAmount(number.text, total.Currency); err != nil {
					return Expense{}, invalid("number", nil, fmt.Sprintf("第 %d 行明细的 %s 不是数字", i+1, number.field), "items", at, number.field)
				}
			}
		}
		expense.Items = append(expense.Items, item)
	}
	return expense, nil
}

// Expense 是这个人的一笔账。
func (s *Service) Expense(ctx context.Context, person, id string) (Expense, error) {
	expense, err := s.store.expense(ctx, id)
	if err != nil || expense.Person != person {
		return Expense{}, cmp.Or(err, ErrNotFound)
	}
	return expense, nil
}

// ExpenseImage 是一笔账的一张原图：imageID 为空时是第一张（没有图的：ErrNotFound）。
func (s *Service) ExpenseImage(ctx context.Context, person, id, imageID string) ([]byte, error) {
	expense, err := s.Expense(ctx, person, id)
	if err != nil {
		return nil, err
	}
	return s.imageIn(expense.Images, imageID)
}

// Expenses 是这个人符合条件的账目（新的在前）。
func (s *Service) Expenses(ctx context.Context, person string, filter Filter) ([]Expense, error) {
	return s.store.list(ctx, person, filter)
}

// Find 按内容找这个人的账目（filter 里没写的不限）：matched 是店名、明细的名称、说明里含有 text 的，一笔不漏、新的在前，
// 可以拿来算合计；related 是文字上没有、意思上最像的几笔（配了嵌入服务时）——总会给最像的，未必真的相关，不能算进合计。
func (s *Service) Find(ctx context.Context, person, text string, filter Filter) (matched, related []Expense, err error) {
	if matched, err = s.store.search(ctx, person, text, filter, 0); err != nil {
		return nil, nil, err
	}
	related, err = s.related(ctx, person, text, filter, matched)
	return matched, related, err
}

// related 是意思上和 text 最像、不在 matched 里、合 filter 的几笔（最像的在前）。
func (s *Service) related(ctx context.Context, person, text string, filter Filter, matched []Expense) ([]Expense, error) {
	var related []Expense
	for _, id := range s.byMeaning(ctx, person, text) {
		if slices.ContainsFunc(matched, func(expense Expense) bool { return expense.ID == id }) {
			continue
		}
		expense, err := s.store.expense(ctx, id)
		switch {
		case errors.Is(err, ErrNotFound): // 刚删掉
			continue
		case err != nil:
			return nil, err
		}
		if expense.Person == person && filter.matches(expense) {
			related = append(related, expense)
		}
	}
	return related, nil
}

// Search 找这个人的账目（不限月份，新的在前，最多 SearchLimit 笔）：店名、明细的名称、说明里含有 text 的，
// 加上意思上最像的几笔（配了嵌入服务时；算不出问句的向量时只按文字找）。给主人看清单用，不拿来算合计（见 Find）。
func (s *Service) Search(ctx context.Context, person, text string) ([]Expense, error) {
	found, err := s.store.search(ctx, person, text, Filter{}, SearchLimit)
	if err != nil {
		return nil, err
	}
	related, err := s.related(ctx, person, text, Filter{}, found)
	if err != nil {
		return nil, err
	}
	found = append(found, related...)
	slices.SortStableFunc(found, func(a, b Expense) int {
		return cmp.Or(b.SpentAt.Compare(a.SpentAt), b.CreatedAt.Compare(a.CreatedAt))
	})
	return found[:min(len(found), SearchLimit)], nil
}

// Update 整笔替换内容（图、建的时间不变；图另有接口改）。
func (s *Service) Update(ctx context.Context, person, id string, draft Draft) (Expense, error) {
	return s.Amend(ctx, person, id, func(current *Draft) { *current = draft })
}

// Amend 改一笔账的其中几项：change 在现在的内容上改。读、改、核对、写在同一把锁里：别处同时改了别的几项，不会拿旧的内容盖掉。
func (s *Service) Amend(ctx context.Context, person, id string, change func(current *Draft)) (Expense, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	_, updated, err := s.amended(ctx, person, id, change)
	if err != nil {
		return Expense{}, err
	}
	if err := s.record(ctx, person, changes.ActionUpdated, id, func(tx *sql.Tx) error { return putExpense(ctx, tx, updated) }); err != nil {
		return Expense{}, err
	}
	s.index.Remove(vectorKey{person, id}) // 改账时库里的向量删掉了：按新的内容重算，旧的不再拿来比
	s.poke()
	return updated, nil
}

// KeepDeleted 是删掉的账目留多久再彻底删；零值 = 一直留着。
func (s *Service) KeepDeleted() time.Duration { return s.keepDeleted }

// Preview 是照 Amend 改会变成什么样（什么都不动，核对也一样）：要主人先点头的，拿它写清改的是什么。
func (s *Service) Preview(ctx context.Context, person, id string, change func(current *Draft)) (before, after Expense, err error) {
	return s.amended(ctx, person, id, change)
}

// amended 取 person 的一笔账，和照 change 改了以后的样子。
func (s *Service) amended(ctx context.Context, person, id string, change func(current *Draft)) (before, after Expense, err error) {
	before, err = s.Expense(ctx, person, id)
	if err != nil {
		return Expense{}, Expense{}, err
	}
	draft := DraftOf(before)
	change(&draft)
	after, err = s.expenseWith(ctx, person, draft, before.Category)
	if err != nil {
		return Expense{}, Expense{}, err
	}
	after.ID, after.Images, after.ReceiptID, after.CreatedAt = before.ID, before.Images, before.ReceiptID, before.CreatedAt
	after.FixedCostID, after.FixedDay, after.FixedAuto = before.FixedCostID, before.FixedDay, before.FixedAuto
	if sameWords(before, after) {
		after.FromOutside = before.FromOutside // 字没动，是谁写的照旧。主人在 App 的表单里改过字的，就是他自己的了
	}
	return before, after, nil
}

// sameWords 判断两笔账上的字（店名、付款方式、说明、明细的名称）一样不一样；金额、时间、分类不看。
func sameWords(a, b Expense) bool {
	return a.Merchant == b.Merchant && a.PaymentMethod == b.PaymentMethod && a.Note == b.Note &&
		slices.EqualFunc(a.Items, b.Items, func(x, y Item) bool { return x.Name == y.Name && x.PlainName == y.PlainName })
}

// Delete 删一笔账：哪里都不再算它，图和内容先留着、能撤销，满 keepDeleted 由 Prune 彻底删。
func (s *Service) Delete(ctx context.Context, person, id string) error {
	s.changing.Lock()
	defer s.changing.Unlock()
	if _, err := s.Expense(ctx, person, id); err != nil {
		return err
	}
	now := s.now().UTC().Truncate(time.Second)
	if err := s.record(ctx, person, changes.ActionDeleted, id, func(tx *sql.Tx) error { return markExpenseDeleted(ctx, tx, id, now) }); err != nil {
		return err
	}
	s.index.Remove(vectorKey{person, id})
	return nil
}

// Categories 是这个人能选的分类：固定的几类在前，主人加的在后。
func (s *Service) Categories(ctx context.Context, person string) ([]Category, error) {
	custom, err := s.store.customCategories(ctx, person)
	if err != nil {
		return nil, err
	}
	categories := make([]Category, 0, len(BuiltinCategories)+len(custom))
	for _, key := range BuiltinCategories {
		categories = append(categories, Category{Key: key, Builtin: true})
	}
	return append(categories, custom...), nil
}

func (s *Service) knownCategory(ctx context.Context, person, key string) (bool, error) {
	categories, err := s.Categories(ctx, person)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(categories, func(category Category) bool { return category.Key == key }), nil
}

// CategoryUsed 判断这个人除了 except 那一笔（空 = 不除）以外，有没有记在这个分类里的账（第一次用到某个分类时提醒主人看一眼）。
func (s *Service) CategoryUsed(ctx context.Context, person, key, except string) (bool, error) {
	return s.store.categoryUsed(ctx, person, key, except)
}

// CategoryOfMerchant 是这个人在这家店最近一笔账的分类（店名整个对上）；没记过、或者都没分类时为空。
func (s *Service) CategoryOfMerchant(ctx context.Context, person, merchant string) (string, error) {
	category, err := s.store.categoryOfMerchant(ctx, person, merchant)
	if err != nil || category == "" {
		return "", err
	}
	known, err := s.knownCategory(ctx, person, category) // 删掉了的分类不拿来补
	if err != nil || !known {
		return "", err
	}
	return category, nil
}

// AddCategory 加一个主人自己的分类（键随机，名字照原样）。
func (s *Service) AddCategory(ctx context.Context, person, name string) (Category, error) {
	name = strings.TrimSpace(name)
	switch {
	case name == "":
		return Category{}, fieldissue.InBody(ErrInvalid, "required", nil, "分类的名字不能为空", "name")
	case utf8.RuneCountInString(name) > MaxTextRunes:
		return Category{}, fieldissue.InBody(ErrInvalid, "maxLength", map[string]string{"limit": strconv.Itoa(MaxTextRunes)},
			fmt.Sprintf("分类的名字最多 %d 字", MaxTextRunes), "name")
	}
	id, err := randomID()
	if err != nil {
		return Category{}, err
	}
	category := Category{Key: "custom-" + id[:12], Name: name}
	return category, s.store.addCategory(ctx, person, category.Key, name, s.now())
}

// DeleteCategory 删一个主人自己的分类（用过它的账目的分类键留着；接口把认不出的键显示成「已删的分类」）。
func (s *Service) DeleteCategory(ctx context.Context, person, key string) error {
	return s.store.deleteCategory(ctx, person, key)
}

// monthRange 是 month 所在的那个月（按服务端的时区）。
func (s *Service) monthRange(month time.Time) (from, to time.Time) {
	local := month.In(s.location)
	from = time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, s.location)
	return from.UTC(), from.AddDate(0, 1, 0).UTC()
}

// MonthLayout 是月份的写法（YYYY-MM）。
const MonthLayout = "2006-01"

// ParseMonth 把「YYYY-MM」变成那个月（按记账的时区）；空 = 这个月。
func (s *Service) ParseMonth(text string) (time.Time, error) {
	if text == "" {
		return s.now().In(s.location), nil
	}
	month, err := time.ParseInLocation(MonthLayout, text, s.location)
	if err != nil {
		return time.Time{}, fieldissue.InQuery(ErrInvalid, "month", "format", nil, "月份要写成 YYYY-MM")
	}
	return month, nil
}

// MonthFilter 是 month 那个月的条件（再按需要加分类、店名）。
func (s *Service) MonthFilter(month time.Time) Filter {
	from, to := s.monthRange(month)
	return Filter{From: from, To: to}
}

// Group 是汇总里的一组（一个分类、一家店）：按币种分开的合计和笔数。
type Group struct {
	Key   string
	Sum   money.Sum
	Count int
}

// DaySum 是一天一共多少（按币种分开）。
type DaySum struct {
	Day time.Time // 家里的日子（00:00 UTC，同 SpentOn）
	Sum money.Sum
}

// Summary 是一个月的汇总：按币种分开的合计、按分类、按店（各自按合计排）；上个月的合计（比较用）。
type Summary struct {
	Month      string // YYYY-MM
	From, To   time.Time
	Count      int
	Sum        money.Sum
	Categories []Group
	Merchants  []Group
	Previous   money.Sum
	Fixed      money.Sum // 里面固定支出的
	Days       []DaySum  // 有账的那几天，新的在前
	Biggest    *Expense  // 最大的一笔（换成默认货币比）；一笔都没有时为 nil
}

// Summarize 汇总 month 那个月；converter 把按币种分开的合计换成默认货币（排序按换算后的大小）。
func (s *Service) Summarize(ctx context.Context, person string, month time.Time, currency string, converter money.Converter) (Summary, error) {
	from, to := s.monthRange(month)
	current, err := s.store.list(ctx, person, Filter{From: from, To: to})
	if err != nil {
		return Summary{}, err
	}
	previousFrom, _ := s.monthRange(from.In(s.location).AddDate(0, -1, 0))
	previous, err := s.store.list(ctx, person, Filter{From: previousFrom, To: from})
	if err != nil {
		return Summary{}, err
	}
	summary := Summary{Month: from.In(s.location).Format(MonthLayout), From: from, To: to, Count: len(current), Sum: money.Sum{}, Previous: money.Sum{}, Fixed: money.Sum{}}
	categories, merchants, days := map[string]*Group{}, map[string]*Group{}, map[time.Time]money.Sum{}
	size := func(sum money.Sum) int64 {
		total, err := converter.Convert(sum, currency)
		if err != nil {
			return 0
		}
		return total.Amount.Micros
	}
	var most int64
	for i, expense := range current {
		summary.Sum.Add(expense.Total)
		if expense.FixedCostID != "" {
			summary.Fixed.Add(expense.Total)
		}
		day := s.SpentOn(expense)
		if days[day] == nil {
			days[day] = money.Sum{}
		}
		days[day].Add(expense.Total)
		if worth := size(money.Sum{expense.Total.Currency: expense.Total.Micros}); worth > most {
			most, summary.Biggest = worth, &current[i]
		}
		for _, grouped := range []struct {
			groups map[string]*Group
			key    string
		}{{categories, expense.Category}, {merchants, expense.Merchant}} {
			group, ok := grouped.groups[grouped.key]
			if !ok {
				group = &Group{Key: grouped.key, Sum: money.Sum{}}
				grouped.groups[grouped.key] = group
			}
			group.Sum.Add(expense.Total)
			group.Count++
		}
	}
	for _, expense := range previous {
		summary.Previous.Add(expense.Total)
	}
	sorted := func(groups map[string]*Group) []Group {
		out := make([]Group, 0, len(groups))
		for _, group := range groups {
			out = append(out, *group)
		}
		slices.SortFunc(out, func(a, b Group) int { return cmp.Or(cmp.Compare(size(b.Sum), size(a.Sum)), cmp.Compare(a.Key, b.Key)) })
		return out
	}
	summary.Categories, summary.Merchants = sorted(categories), sorted(merchants)
	for day, sum := range days {
		summary.Days = append(summary.Days, DaySum{Day: day, Sum: sum})
	}
	slices.SortFunc(summary.Days, func(a, b DaySum) int { return b.Day.Compare(a.Day) })
	return summary, nil
}

func randomID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// ErasePerson 删掉这个人的全部账目（删掉了还没到期的也算）、小票（连原图）、自己加的分类、改动记录（彻底删账号时用）。
func (s *Service) ErasePerson(ctx context.Context, person string) error {
	images, err := s.store.everyImageOf(ctx, person)
	if err != nil {
		return err
	}
	var failed error
	for _, id := range images { // 原图在记录前面删：半路停了、有删不掉的，记录都还在，下次接着删
		if err := s.images.Remove(id); err != nil {
			failed = errors.Join(failed, fmt.Errorf("删原图 %s: %w", id, err))
		}
	}
	if failed != nil {
		return failed
	}
	if err := s.store.erasePerson(ctx, person); err != nil {
		return err
	}
	s.index.RemoveFunc(func(key vectorKey) bool { return key.person == person })
	return nil
}
