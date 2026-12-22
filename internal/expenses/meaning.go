package expenses

import (
	"cmp"
	"context"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/embedding"
	"github.com/bukahou/haro/internal/vectorindex"
)

// 按意思找账目：和长期记忆同一套做法（嵌入服务把文字变成向量，向量存在库里，检索在内存里）。小票上印的是一种语言、
// 主人搜的时候用另一种（「掃除機」和「吸尘器」）也找得到。没配嵌入服务时只按文字找。

// Embedder 把文字变成向量（embedding.Client 实现）。
type Embedder interface {
	EmbedQuery(ctx context.Context, text string) ([]float32, error)
	EmbedDocuments(ctx context.Context, texts []string) ([][]float32, error)
	Model() string
}

// 按意思找的定值（和长期记忆同一个口径）。
const (
	// searchByMeaning：搜的时候按意思找的取最像的几笔（按文字找到的都算上，到 SearchLimit 为止）
	searchByMeaning = 5
	// queryEmbedTimeout：搜的时候算问句的向量最多等这么久，等不到就只按文字找（主人在等）
	queryEmbedTimeout = 3 * time.Second
	// indexInterval：后台多久看一次有没有没算过向量的账目；记账、改账时马上看
	indexInterval = time.Minute
	// indexBatch、indexBatchesPerRound：后台一次嵌入几笔、每一轮最多做几批（补以前的账时不一口气占满嵌入服务）
	indexBatch           = 16
	indexBatchesPerRound = 50
)

// vectorKey 是索引里的一笔账：属于谁、账目编号。
type vectorKey struct{ person, id string }

func newVectorIndex() *vectorindex.Index[vectorKey] {
	return vectorindex.New(func(a, b vectorKey) int { return cmp.Compare(a.id, b.id) })
}

// meaningText 是一笔账拿去算向量的文字：店名、明细的名称（有通俗名时也带上）、说明，一行一项（不加任何语言的标签）。
func meaningText(expense Expense) string {
	lines := []string{expense.Merchant}
	for _, item := range expense.Items {
		lines = append(lines, strings.TrimSpace(item.Name+" "+item.PlainName))
	}
	lines = append(lines, expense.Note)
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// poke 让后台马上看一遍有没有没算过向量的（不阻塞）。
func (s *Service) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// runIndex 在后台把账目的向量补齐，直到 ctx 结束：先把库里已有的向量载入索引，之后每隔 indexInterval（或记账、改账时马上）
// 把没算过向量的账目算上、存下、放进索引。嵌入服务连不上时等下一次再试（开始失败、恢复时各记一条日志）。
func (s *Service) runIndex(ctx context.Context) {
	loaded := false
	for {
		if !loaded {
			loaded = s.loadVectors(ctx)
		}
		if loaded {
			s.indexPending(ctx)
		}
		timer := time.NewTimer(indexInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.wake:
		case <-timer.C:
		}
		timer.Stop()
	}
}

// loadVectors 把库里这个模型的向量载入索引；读不出来时记警告、返回 false（下一次再载）。
func (s *Service) loadVectors(ctx context.Context) bool {
	s.changing.Lock() // 和改账、删账排开：旧内容的向量不能在它们之后又放回索引
	defer s.changing.Unlock()
	vectors, err := s.store.vectors(ctx, s.embedder.Model())
	if err != nil {
		s.logger.Warn("载入账目的向量失败：过一会儿再试", "err", err)
		return false
	}
	for _, item := range vectors {
		s.index.Put(vectorKey{item.Person, item.ID}, item.Vector)
	}
	s.logger.Info("账目的向量已载入", "model", s.embedder.Model(), "expenses", len(vectors))
	return true
}

// indexPending 算还没有向量的账目（每一轮最多 indexBatchesPerRound 批）。
func (s *Service) indexPending(ctx context.Context) {
	model := s.embedder.Model()
	for range indexBatchesPerRound {
		pending, err := s.store.unindexed(ctx, model, indexBatch)
		if err != nil {
			s.logger.Warn("读没算过向量的账目失败", "err", err)
			return
		}
		if len(pending) == 0 {
			return
		}
		texts := make([]string, len(pending))
		for i, expense := range pending {
			texts[i] = meaningText(expense)
		}
		vectors, failed, err := s.batches.Embed(ctx, s.embedder, texts)
		if err != nil {
			if s.failing.CompareAndSwap(false, true) {
				s.logger.Warn("嵌入服务连不上：账目照样记，向量之后补", "err", err)
			}
			return
		}
		if s.failing.CompareAndSwap(true, false) {
			s.logger.Info("嵌入服务恢复了：接着补账目的向量")
		}
		for i, expense := range pending {
			if failed[i] != nil { // 占个位置：不挡住后面的，也不每次都重算（改了这笔账会再算）
				s.logger.Warn("这笔账算不了向量：按意思找不到它，按文字照样找得到", "expense", expense.ID, "chars", len([]rune(texts[i])), "err", failed[i])
				vectors[i] = embedding.Placeholder()
			}
			if err := s.keepVector(ctx, expense, model, vectors[i]); err != nil {
				s.logger.Warn("存账目的向量失败", "expense", expense.ID, "err", err)
				return
			}
		}
	}
}

// keepVector 存下一笔账的向量、放进索引；算的这段时间里主人改了、删了这笔账的不存，下一批按新的内容重算。
func (s *Service) keepVector(ctx context.Context, indexed Expense, model string, vector []float32) error {
	s.changing.Lock()
	defer s.changing.Unlock()
	saved, err := s.store.saveVector(ctx, indexed, model, vector)
	if err == nil && saved {
		s.index.Put(vectorKey{indexed.Person, indexed.ID}, vector)
	}
	return err
}

// byMeaning 是这个人意思上和 text 最像的几笔账的编号（最像的在前）。没配嵌入服务、或者等不到问句的向量时为空（只按文字找）。
func (s *Service) byMeaning(ctx context.Context, person, text string) []string {
	if s.embedder == nil {
		return nil
	}
	embedCtx, cancel := context.WithTimeout(ctx, queryEmbedTimeout)
	defer cancel()
	query, err := s.embedder.EmbedQuery(embedCtx, text)
	if err != nil {
		s.logger.Warn("算不出搜账目的问句的向量：这次只按文字找", "err", err)
		return nil
	}
	var ids []string
	for _, hit := range s.index.Search(query, func(key vectorKey) bool { return key.person == person }, searchByMeaning) {
		ids = append(ids, hit.Key.id)
	}
	return ids
}
