package expenses

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"time"

	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/fieldissue"
)

// 一笔的几张图（按顺序）：交小票时一次交 1–MaxImages 张；没入账之前加、删、调顺序都会按新的几张重新读草稿
// （只按最后一次读，之前没读完的取消）；入账以后图只是凭证，加、删、调顺序都不重新读，金额照旧手改。

// parseRun 是一张小票正在后台解析的那一次：图的 revision 和取消它的办法。
type parseRun struct {
	revision int64
	cancel   context.CancelFunc
}

// beginParse 记下这一次解析；同一张小票之前那次还在（读的是旧的图）就取消它。
func (s *Service) beginParse(receipt Receipt, cancel context.CancelFunc) {
	s.parseMu.Lock()
	defer s.parseMu.Unlock()
	if previous, ok := s.parses[receipt.ID]; ok && previous.revision < receipt.Revision {
		previous.cancel()
	}
	s.parses[receipt.ID] = parseRun{revision: receipt.Revision, cancel: cancel}
}

// endParse 这一次解析结束：还是它在记着时才去掉（之后又开始的那次留着）。
func (s *Service) endParse(receipt Receipt) {
	s.parseMu.Lock()
	defer s.parseMu.Unlock()
	if current, ok := s.parses[receipt.ID]; ok && current.revision == receipt.Revision {
		delete(s.parses, receipt.ID)
	}
}

// normalizeImages 检查交来的几张图、都整理好（转正、缩小、存成 JPEG）。
func (s *Service) normalizeImages(images [][]byte) ([]attachments.Picture, error) {
	pictures := make([]attachments.Picture, 0, len(images))
	for i, data := range images {
		picture, err := attachments.Normalize(data)
		if err != nil {
			return nil, fmt.Errorf("第 %d 张图: %w", i+1, err)
		}
		if picture.MetadataErr != nil {
			s.logger.Warn("照片自带的方向、拍摄时间没读出来：照原样收", "err", picture.MetadataErr)
		}
		pictures = append(pictures, picture)
	}
	return pictures, nil
}

// storedImages 是写进文件的几张图：编号按顺序，times、digests 见 Receipt 的 PhotoTimes、PhotoDigests。
type storedImages struct {
	ids            []string
	times, digests map[string]string
}

// storePictures 把整理好的几张图写进文件。中途出错时已经写的删掉。
func (s *Service) storePictures(pictures []attachments.Picture) (storedImages, error) {
	stored := storedImages{times: map[string]string{}, digests: map[string]string{}}
	for _, picture := range pictures {
		id, err := randomID()
		if err == nil {
			err = s.images.Write(id, picture.JPEG)
		}
		if err != nil {
			s.removeImages(stored.ids, "没存完的图", "")
			return storedImages{}, err
		}
		stored.ids = append(stored.ids, id)
		stored.digests[id] = digestOf(picture)
		if picture.TakenAt != "" {
			stored.times[id] = picture.TakenAt
		}
	}
	return stored, nil
}

// digestOf 是一张图内容的摘要：同一个文件整理出来总是一样，在对话里发、在记账页交都认得出来。
func digestOf(picture attachments.Picture) string {
	sum := sha256.Sum256(picture.JPEG)
	return hex.EncodeToString(sum[:])
}

// storeImages 整理好交来的几张图、写进文件（先都检查过再写）。
func (s *Service) storeImages(images [][]byte) (storedImages, error) {
	pictures, err := s.normalizeImages(images)
	if err != nil {
		return storedImages{}, err
	}
	return s.storePictures(pictures)
}

// PersonImageIDs 是这个人现在的账目、还没入账的小票记着的图片编号（导出时估大小用）。
func (s *Service) PersonImageIDs(ctx context.Context, person string) ([]string, error) {
	return s.store.personImageIDs(ctx, person)
}

// ImageIDs 是所有人的小票、账目记着的图片编号（核对哪些图片文件没有记录时用）。
func (s *Service) ImageIDs(ctx context.Context) ([]string, error) { return s.store.imageIDs(ctx) }

// removeImages 当场删掉这些图的文件（小票的、没存成的；记录已经删了，删不掉的记一条警告，不挡主人的操作）。
func (s *Service) removeImages(images []string, what, owner string) {
	for _, id := range images {
		if err := s.images.Remove(id); err != nil {
			s.logger.Warn("删原图出错（记录已删）", "what", what, "owner", owner, "image", id, "err", err)
		}
	}
}

// imageIn 是这几张图里的一张：imageID 为空时是第一张；不在里面（或者一张都没有）时 ErrNotFound。
func (s *Service) imageIn(images []string, imageID string) ([]byte, error) {
	switch {
	case len(images) == 0:
		return nil, ErrNotFound
	case imageID == "":
		imageID = images[0]
	case !slices.Contains(images, imageID):
		return nil, ErrNotFound
	}
	data, err := s.images.Read(imageID)
	if errors.Is(err, fs.ErrNotExist) { // 例如还原了旧的库，图已经删了
		s.logger.Warn("原图的记录在、文件没了：当成没有这张图", "image", imageID)
		return nil, ErrNotFound
	}
	return data, err
}

// reordered 是按 order 排好的这几张图：order 要是现有的图、每张正好一次，不然报哪一项不对。
func reordered(images, order []string) ([]string, error) {
	if !slices.Equal(slices.Sorted(slices.Values(order)), slices.Sorted(slices.Values(images))) { // 编号各不相同：排好序一样 = 正好每张一次
		return nil, fieldissue.InBody(ErrInvalid, "images_order", nil, "顺序里要是这一笔现有的图、每张正好一次", "image_ids")
	}
	return slices.Clone(order), nil
}

// --- 还没入账的小票：改了图就重新读

// AddReceiptImage 给一张还没入账的小票加一张图（排在最后），按新的几张重新读。
func (s *Service) AddReceiptImage(ctx context.Context, person, id string, data []byte) (Receipt, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	receipt, err := s.Receipt(ctx, person, id)
	if err != nil {
		return Receipt{}, err
	}
	switch {
	case receipt.Status == StatusConfirmed:
		return Receipt{}, ErrState
	case len(receipt.Images) >= MaxImages:
		return Receipt{}, ErrImageLimit
	}
	added, err := s.storeImages([][]byte{data})
	if err != nil {
		return Receipt{}, err
	}
	receipt.PhotoTimes, receipt.PhotoDigests = maps.Clone(receipt.PhotoTimes), maps.Clone(receipt.PhotoDigests)
	maps.Copy(receipt.PhotoTimes, added.times)
	maps.Copy(receipt.PhotoDigests, added.digests)
	changed, err := s.reparse(ctx, receipt, append(slices.Clone(receipt.Images), added.ids...))
	if err != nil {
		s.removeImages(added.ids, "没加上的图", id)
	}
	return changed, err
}

// RemoveReceiptImage 从一张还没入账的小票里去掉一张图（文件跟着删），按剩下的重新读。最后一张不能去掉（ErrLastImage：要不要了就作废）。
func (s *Service) RemoveReceiptImage(ctx context.Context, person, id, imageID string) (Receipt, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	receipt, err := s.Receipt(ctx, person, id)
	if err != nil {
		return Receipt{}, err
	}
	switch {
	case receipt.Status == StatusConfirmed:
		return Receipt{}, ErrState
	case !slices.Contains(receipt.Images, imageID):
		return Receipt{}, ErrNotFound
	case len(receipt.Images) == 1:
		return Receipt{}, ErrLastImage
	}
	changed, err := s.reparse(ctx, receipt, slices.DeleteFunc(slices.Clone(receipt.Images), func(image string) bool { return image == imageID }))
	if err == nil {
		s.removeImages([]string{imageID}, "去掉的图", id)
	}
	return changed, err
}

// ReorderReceiptImages 给一张还没入账的小票的图调顺序，按新的顺序重新读。
func (s *Service) ReorderReceiptImages(ctx context.Context, person, id string, order []string) (Receipt, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	receipt, err := s.Receipt(ctx, person, id)
	if err != nil {
		return Receipt{}, err
	}
	if receipt.Status == StatusConfirmed {
		return Receipt{}, ErrState
	}
	images, err := reordered(receipt.Images, order)
	if err != nil {
		return Receipt{}, err
	}
	return s.reparse(ctx, receipt, images)
}

// reparse 存下这张小票新的几张图（revision 加一、回到 parsing），在后台按它们重新读（之前那次取消）。去掉了的图，拍摄时间、摘要也不留。
func (s *Service) reparse(ctx context.Context, receipt Receipt, images []string) (Receipt, error) {
	now := s.now().UTC().Truncate(time.Second)
	gone := func(image, _ string) bool { return !slices.Contains(images, image) }
	receipt.Images, receipt.PhotoTimes, receipt.PhotoDigests = images, maps.Clone(receipt.PhotoTimes), maps.Clone(receipt.PhotoDigests)
	maps.DeleteFunc(receipt.PhotoTimes, gone)
	maps.DeleteFunc(receipt.PhotoDigests, gone)
	revision, err := s.store.changeReceiptImages(ctx, receipt, now)
	if err != nil {
		return Receipt{}, err
	}
	receipt.Revision, receipt.Status, receipt.Draft, receipt.Failure, receipt.Matching, receipt.UpdatedAt = revision, StatusParsing, nil, "", Matching{}, now
	s.work.Go(func() { s.parse(receipt) })
	return receipt, nil
}

// --- 入账了的：图只是凭证，不重新读

// AddExpenseImage 给一笔账加一张图（排在最后；手记的也可以补）。
func (s *Service) AddExpenseImage(ctx context.Context, person, id string, data []byte) (Expense, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	expense, err := s.Expense(ctx, person, id)
	if err != nil {
		return Expense{}, err
	}
	if len(expense.Images) >= MaxImages {
		return Expense{}, ErrImageLimit
	}
	added, err := s.storeImages([][]byte{data})
	if err != nil {
		return Expense{}, err
	}
	changed, err := s.setExpenseImages(ctx, expense, append(slices.Clone(expense.Images), added.ids...))
	if err != nil {
		s.removeImages(added.ids, "没加上的图", id)
	}
	return changed, err
}

// RemoveExpenseImage 从一笔账里去掉一张图（一张都不剩也行）：文件先留着、能撤销，满 keepDeleted 由 Prune 删。
func (s *Service) RemoveExpenseImage(ctx context.Context, person, id, imageID string) (Expense, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	expense, err := s.Expense(ctx, person, id)
	if err != nil {
		return Expense{}, err
	}
	if !slices.Contains(expense.Images, imageID) {
		return Expense{}, ErrNotFound
	}
	return s.setExpenseImages(ctx, expense, slices.DeleteFunc(slices.Clone(expense.Images), func(image string) bool { return image == imageID }))
}

// ReorderExpenseImages 给一笔账的图调顺序。
func (s *Service) ReorderExpenseImages(ctx context.Context, person, id string, order []string) (Expense, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	expense, err := s.Expense(ctx, person, id)
	if err != nil {
		return Expense{}, err
	}
	images, err := reordered(expense.Images, order)
	if err != nil {
		return Expense{}, err
	}
	return s.setExpenseImages(ctx, expense, images)
}

func (s *Service) setExpenseImages(ctx context.Context, expense Expense, images []string) (Expense, error) {
	now := s.now().UTC().Truncate(time.Second)
	if err := s.record(ctx, expense.Person, changes.ActionUpdated, expense.ID, func(tx *sql.Tx) error {
		return setExpenseImages(ctx, tx, expense.ID, images, now)
	}); err != nil {
		return Expense{}, err
	}
	expense.Images, expense.UpdatedAt = images, now
	return expense, nil
}
