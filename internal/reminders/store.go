package reminders

import (
	"context"
	"time"
)

// Store 是提醒的存储。时间进出都是 UTC。按人的操作（Cancel、Restore 等）只动这个人的提醒。
type Store interface {
	// Add 存一条新的提醒，返回带编号和创建时间的那条。
	Add(ctx context.Context, reminder Reminder) (Reminder, error)
	// CountActive 是这个人在用的提醒有几条，不算挂在日程上的（那些由日历数）。
	CountActive(ctx context.Context, person string) (int, error)
	// Active 是这个人在用的提醒，按下一次到点排。
	Active(ctx context.Context, person string) ([]Reminder, error)
	// Cancelled 是这个人最近取消的 limit 条（最近取消的在前）。
	Cancelled(ctx context.Context, person string, limit int) ([]Reminder, error)
	// Get 取这个人的一条提醒（取消了的也算）；没有返回 ErrNotFound。
	Get(ctx context.Context, person string, id int64) (Reminder, error)
	// Cancel 取消这个人在用的一条（软删除）；没有、已经取消了、不会再到点的（响过了，不在 Active 里）返回 ErrNotFound。
	Cancel(ctx context.Context, person string, id int64, at time.Time) (Reminder, error)
	// Restore 恢复这个人取消了的一条，下一次到点改成 next；没有或没取消返回 ErrNotFound。
	Restore(ctx context.Context, person string, id int64, next time.Time) (Reminder, error)
	// Due 是所有人在用、到了 at（含）还没说的提醒，按到点排。
	Due(ctx context.Context, at time.Time) ([]Reminder, error)
	// NextDue 是所有在用的提醒里、after 之后（不含）最早的下一次到点；没有返回 false。
	NextDue(ctx context.Context, after time.Time) (time.Time, bool, error)
	// Spoken 记下 occurrence 那一次到点说出来了：说的时间，下一次到点（零值 = 不会再到点）。已取消的、已经改排到别的时间的不改。
	Spoken(ctx context.Context, id int64, occurrence, at, next time.Time) error
	// Missed 记下这次到点错过了（missedAt 是那一次到点），下一次到点改成 next（零值 = 不会再到点）。已取消的不改。
	Missed(ctx context.Context, id int64, missedAt, next time.Time) error
	// Unannounced 是这个人错过了、还没告诉他的提醒（没取消的）。
	Unannounced(ctx context.Context, person string) ([]Reminder, error)
	// AllUnannounced 是所有人错过了、还没告诉的提醒（没取消的）。
	AllUnannounced(ctx context.Context) ([]Reminder, error)
	// MissTold 记下错过的这几条已经告诉主人了。
	MissTold(ctx context.Context, ids ...int64) error
	// ForEvent 是一条日程在用的提醒；ReplaceForEvent 把它们换成 alerts（日程建了、改了、删了；空 = 只去掉），要么都换成、要么
	// 都不动。提前量没变的还是原来那一条（编号不变：模型在对话里记着的编号、正在说的那一次都还对得上）；同一个提前量以前取消过的，
	// 又挂上就不算取消了，也用回原来那一条。换掉的不算主人取消的：错过了、还没告诉主人的那几条留着告诉他，只是不会再到点。
	ForEvent(ctx context.Context, eventID string) ([]Reminder, error)
	ReplaceForEvent(ctx context.Context, eventID string, alerts []Reminder) error
	// Armed 是所有人挂在日程上、还会到点（或到了点还没说）的提醒。
	Armed(ctx context.Context) ([]Reminder, error)
	// Unadopted 是还没挂到日程上的在用提醒；Adopt 把一条挂到日程上（规则清掉，之后下一次到点问日历）。
	Unadopted(ctx context.Context) ([]Reminder, error)
	// Forget 彻底删掉这几条日程的全部提醒（取消了的、错过了的），和 before 或更早取消的、没挂在日程上的旧提醒；找不回来。
	Forget(ctx context.Context, eventIDs []string, before time.Time) error
	// ErasePerson 删掉这个人的全部提醒（含取消了的），彻底删账号时用。
	ErasePerson(ctx context.Context, person string) error
	Adopt(ctx context.Context, id int64, eventID string) error
	Close() error
}
