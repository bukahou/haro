package chat

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/bukahou/haro/internal/conversationstore"
)

// EmptyKept：建了一直没说过一句的对话留这么久（来历：用户 2026-12-25 定的第 2 条，满一天清掉；和没发出去的图片 UnsentKept 一样久）。
const EmptyKept = UnsentKept

// ClearEmpty 彻底删掉 before 或更早建的、一句都没说过的对话（怎样算空的见 conversationstore.EmptyThreads），连同没发出去的图片、文件；返回清了几条。
// 正在答的、内存里说过话还没存进库的、别的库里有东西挂着的留着。一条一条地清，一条出错不耽误别的，没清成的下次再来。
func (s *Service) ClearEmpty(ctx context.Context, before time.Time) (cleared int, err error) {
	threads, err := s.store.EmptyThreads(ctx, before)
	if err != nil {
		return 0, err
	}
	var failed []error
	for _, thread := range threads {
		if ctx.Err() != nil {
			return cleared, errors.Join(append(failed, ctx.Err())...)
		}
		gone, err := s.clearEmptyThread(ctx, thread, before)
		if err != nil {
			failed = append(failed, fmt.Errorf("对话 %s: %w", thread.ID, err))
		}
		if gone {
			cleared++
		}
	}
	if s.images != nil { // 上次清掉了对话、文件还没删成的也在里面
		_, err := s.store.RemovePurgedImages(ctx, s.images.Remove)
		failed = append(failed, err)
	}
	return cleared, errors.Join(failed...)
}

func (s *Service) clearEmptyThread(ctx context.Context, thread conversationstore.Thread, before time.Time) (bool, error) {
	for _, refers := range s.references {
		if refers, err := refers(ctx, thread.Person, thread.ID); err != nil || refers {
			return false, err
		}
	}
	s.clearing.Lock()
	defer s.clearing.Unlock()
	if s.Answering(thread.Person, thread.ID) || s.open != nil && s.open.Spoken(thread.Person, thread.ID) {
		return false, nil
	}
	gone, err := s.store.DeleteEmptyThread(ctx, thread.Person, thread.ID, before)
	if gone && s.open != nil {
		s.open.ForgetThread(thread.Person, thread.ID)
	}
	return gone, err
}
