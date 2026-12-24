package dataexport

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bukahou/haro/internal/accounts"
)

// 定值：做好留多久；一份最多多大；做完盘上至少还要剩多少（别的功能要写库，不能被它占满）；多久清一次到期的。
const (
	KeepFor    = 24 * time.Hour
	MaxBytes   = 5 << 30
	reserve    = 200 << 20
	cleanEvery = 10 * time.Minute
)

// 没做成的原因（DataExport.Problem）。
const (
	ProblemInterrupted = "interrupted" // 服务端中途重启了
	ProblemNoSpace     = "no_space"
	ProblemTooLarge    = "too_large"
	ProblemInternal    = "internal"
)

// 现在不能做的原因（errors.Is 判断）；盘不够是 *SpaceError。
var (
	// ErrRunning：他的正在做
	ErrRunning = errors.New("正在做他的那一份")
	// ErrBusy：正在做别人的
	ErrBusy = errors.New("正在做另一份")
	// ErrNone：没有做好的那一份（没做过、还没做好、过期删掉了）
	ErrNone = errors.New("没有做好的导出")
)

// SpaceError 是盘不够：大约要多少、现在能给多少（字节）。
type SpaceError struct{ Need, Have int64 }

func (e *SpaceError) Error() string {
	return fmt.Sprintf("要约 %d 字节，数据盘只能给 %d 字节", e.Need, e.Have)
}
func (e *SpaceError) Unwrap() error { return ErrNoSpace }

// Records 记着每个账号最近的那一份（accounts.Store 实现）。
type Records interface {
	SaveExport(ctx context.Context, export accounts.DataExport) error
	ExportOf(ctx context.Context, accountID string) (accounts.DataExport, bool, error)
	Exports(ctx context.Context) ([]accounts.DataExport, error)
	RemoveExport(ctx context.Context, accountID string) error
}

// Source 写一个账号的内容。
type Source interface {
	// WriteExport 把这个账号的主人现在看得到的全部写进 archive，给人看的字用 language
	WriteExport(ctx context.Context, account accounts.Account, language string, archive *Archive) error
}

// Options 是导出要用的。
type Options struct {
	Dir     string // 放在哪（数据盘上，单独一个目录）
	Records Records
	// Size 是一个账号的大约多大（往多了估）；nil = 不知道，不先看放不放得下
	Size func(ctx context.Context, account accounts.Account) (int64, error)
	// Tell 告诉他做好了、没做成（重启以后补告诉的也走这里）；nil = 不告诉
	Tell   func(export accounts.DataExport)
	Logger *slog.Logger
	// Free 是 Dir 所在的盘还剩多少；nil = 问系统。Now 是现在；nil = time.Now
	Free func(dir string) (int64, error)
	Now  func() time.Time
}

// Service 做、存、删导出。
type Service struct {
	Options
	lifetime context.Context
	stop     context.CancelFunc
	work     sync.WaitGroup

	mu      sync.Mutex
	source  Source
	current *running // 正在做的；nil = 没有
}

type running struct {
	account string
	export  string // 哪一份（编号）
	cancel  context.CancelFunc
	done    chan struct{}
	step    string
}

// Open 建好存导出的目录，收拾上次留下的（见 clean）。目录建不了、收拾不成的只记错误：别的功能照常，之后每次清理时再来，做导出时照实说没做成。
func Open(ctx context.Context, options Options) *Service {
	if options.Free == nil {
		options.Free = freeBytes
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	lifetime, stop := context.WithCancel(context.Background())
	s := &Service{Options: options, lifetime: lifetime, stop: stop}
	if err := errors.Join(s.makeDir(), s.clean(ctx)); err != nil {
		options.Logger.Error("收拾上次留下的导出出错（过一会儿再试）", "err", err)
	}
	return s
}

func (s *Service) makeDir() error {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return fmt.Errorf("建放导出的目录: %w", err)
	}
	return nil
}

// UseSource 接上写内容的那一边；开始接待之前调用一次。
func (s *Service) UseSource(source Source) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.source = source
}

// Run 隔一阵删掉到期的，随 ctx 结束。
func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(cleanEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.clean(ctx); err != nil && ctx.Err() == nil {
				s.Logger.Error("清到期的导出出错（过一会儿再试）", "err", err)
			}
		}
	}
}

// Close 停下正在做的，等它退出（下次启动记成没做成）。
func (s *Service) Close() error {
	s.stop()
	s.work.Wait()
	return nil
}

// clean 删掉到期的、没有主的文件；写着正在做、其实没有在做的（上次停机时没做完、结果没记下来）记成没做成，告诉他。
// 先删文件再写库：盘满了写不进库时，得先腾出地方。一样没做成不耽误别的。
func (s *Service) clean(ctx context.Context) error {
	abandoned, err := s.cleanUp(ctx)
	for _, export := range abandoned {
		s.Logger.Warn("导出没做完就停了：记成没做成", "account", export.AccountID)
		s.tell(export)
	}
	return err
}

func (s *Service) cleanUp(ctx context.Context) (abandoned []accounts.DataExport, err error) {
	s.mu.Lock() // 和开始做、做好排开：正在写的文件还没有记成做好，不能当成没有主的
	defer s.mu.Unlock()
	exports, err := s.Records.Exports(ctx)
	if err != nil {
		return nil, err
	}
	keep := map[string]bool{}
	var changed []accounts.DataExport
	for _, export := range exports {
		switch {
		case export.State == accounts.ExportRunning && s.current != nil && s.current.export == export.ID:
			keep[partName(export.ID)] = true
		case export.State == accounts.ExportRunning:
			export.State, export.Problem, export.FinishedAt = accounts.ExportFailed, ProblemInterrupted, s.Now()
			changed = append(changed, export)
		case export.State != accounts.ExportReady:
		case s.Now().Before(export.ExpiresAt):
			keep[fileName(export.ID)] = true
		default:
			export.State = accounts.ExportExpired
			changed = append(changed, export)
		}
	}
	entries, err := os.ReadDir(s.Dir)
	for _, entry := range entries {
		if ours := strings.HasSuffix(entry.Name(), partSuffix) || strings.HasSuffix(entry.Name(), fileSuffix); ours && !keep[entry.Name()] {
			err = errors.Join(err, removeFile(filepath.Join(s.Dir, entry.Name())))
		}
	}
	for _, export := range changed {
		switch saved := s.Records.SaveExport(ctx, export); {
		case saved != nil:
			err = errors.Join(err, saved)
		case export.State == accounts.ExportFailed:
			abandoned = append(abandoned, export)
		default:
			s.Logger.Info("导出满期限：删掉", "account", export.AccountID)
		}
	}
	return abandoned, err
}

const (
	partSuffix = ".part"
	fileSuffix = ".zip"
)

func partName(id string) string { return id + partSuffix }
func fileName(id string) string { return id + fileSuffix }

// Start 开始做一份（原来做好的那份删掉）；马上返回，在后台做。现在不能做时返回为什么（ErrRunning、ErrBusy、*SpaceError）。
func (s *Service) Start(ctx context.Context, account accounts.Account, language string) (accounts.DataExport, error) {
	need := int64(0)
	if s.Size != nil {
		var err error
		if need, err = s.Size(ctx, account); err != nil {
			return accounts.DataExport{}, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.lifetime.Err() != nil:
		return accounts.DataExport{}, s.lifetime.Err()
	case s.source == nil:
		return accounts.DataExport{}, errors.New("还没接上导出的内容")
	case s.current != nil && s.current.account == account.ID:
		return accounts.DataExport{}, ErrRunning
	case s.current != nil:
		return accounts.DataExport{}, ErrBusy
	case need > MaxBytes:
		return accounts.DataExport{}, ErrTooLarge
	}
	old, had, err := s.Records.ExportOf(ctx, account.ID)
	if err != nil {
		return accounts.DataExport{}, err
	}
	if err := s.makeDir(); err != nil {
		return accounts.DataExport{}, err
	}
	free, err := s.Free(s.Dir)
	if err != nil {
		return accounts.DataExport{}, err
	}
	if had && old.State == accounts.ExportReady { // 做新的时候旧的删掉，腾得出来
		free += old.Bytes
	}
	if have := free - reserve; need > have {
		return accounts.DataExport{}, &SpaceError{Need: need, Have: max(have, 0)}
	}
	id, err := newID()
	if err != nil {
		return accounts.DataExport{}, err
	}
	export := accounts.DataExport{AccountID: account.ID, ID: id, State: accounts.ExportRunning, Language: language, CreatedAt: s.Now()}
	if err := s.Records.SaveExport(ctx, export); err != nil {
		return accounts.DataExport{}, err
	}
	if had {
		if err := removeFile(filepath.Join(s.Dir, fileName(old.ID))); err != nil {
			s.Logger.Warn("删上一份导出出错（之后清理时再删）", "account", account.ID, "err", err)
		}
	}
	making, cancel := context.WithCancel(s.lifetime)
	job := &running{account: account.ID, export: export.ID, cancel: cancel, done: make(chan struct{})}
	s.current = job
	s.Logger.Info("开始导出", "account", account.ID, "estimated_bytes", need)
	s.work.Go(func() {
		defer cancel()
		s.make(making, job, account, export)
	})
	return export, nil
}

// make 做一份；服务端在关时不记结果（下次启动记成没做成）。
func (s *Service) make(ctx context.Context, job *running, account accounts.Account, export accounts.DataExport) {
	started := s.Now()
	bytes, err := s.write(ctx, job, account, export)
	s.mu.Lock()
	discarded := ctx.Err() != nil && s.lifetime.Err() == nil // 他不要了、注销了：记录由那一边删
	switch {
	case ctx.Err() != nil:
		err = ctx.Err()
	case err == nil:
		export.State, export.Bytes, export.FinishedAt, export.ExpiresAt = accounts.ExportReady, bytes, s.Now(), s.Now().Add(KeepFor)
	default:
		export.State, export.Problem, export.FinishedAt = accounts.ExportFailed, problemOf(err), s.Now()
	}
	part, whole := filepath.Join(s.Dir, partName(export.ID)), filepath.Join(s.Dir, fileName(export.ID))
	saving, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if export.State == accounts.ExportReady {
		if err = os.Rename(part, whole); err == nil {
			err = s.Records.SaveExport(saving, export)
		}
		if err != nil {
			export.State, export.Problem, export.Bytes, export.ExpiresAt = accounts.ExportFailed, ProblemInternal, 0, time.Time{}
			_ = removeFile(whole) // 删不掉的之后清理时再删
		}
	}
	if export.State == accounts.ExportFailed {
		err = errors.Join(err, s.Records.SaveExport(saving, export))
	}
	_ = removeFile(part)
	s.current = nil
	close(job.done)
	s.mu.Unlock()
	switch {
	case discarded:
		s.Logger.Info("导出做到一半不要了", "account", account.ID)
	case ctx.Err() != nil:
	case err != nil:
		s.Logger.Error("导出没做成", "account", account.ID, "problem", export.Problem, "err", err)
		s.tell(export)
	default:
		s.Logger.Info("导出做好了", "account", account.ID, "bytes", bytes, "elapsed", s.Now().Sub(started).Round(time.Second))
		s.tell(export)
	}
}

func (s *Service) write(ctx context.Context, job *running, account accounts.Account, export accounts.DataExport) (bytes int64, err error) {
	file, err := os.OpenFile(filepath.Join(s.Dir, partName(export.ID)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	s.mu.Lock()
	source := s.source
	s.mu.Unlock()
	archive := newArchive(ctx, file, MaxBytes, func() (int64, error) { return s.Free(s.Dir) }, reserve, func(step string) {
		s.mu.Lock()
		job.step = step
		s.mu.Unlock()
	})
	if err := source.WriteExport(ctx, account, export.Language, archive); err != nil {
		return 0, err
	}
	if err := archive.close(); err != nil {
		return 0, err
	}
	return archive.out.written, file.Sync()
}

func problemOf(err error) string {
	switch {
	case errors.Is(err, ErrNoSpace):
		return ProblemNoSpace
	case errors.Is(err, ErrTooLarge):
		return ProblemTooLarge
	}
	return ProblemInternal
}

func (s *Service) tell(export accounts.DataExport) {
	if s.Tell != nil {
		s.Tell(export)
	}
}

// Of 是这个账号最近的那一份，和做到哪了（在做时）；没做过时 ok 为 false。
func (s *Service) Of(ctx context.Context, accountID string) (export accounts.DataExport, step string, ok bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if export, ok, err = s.Records.ExportOf(ctx, accountID); err != nil || !ok {
		return export, "", ok, err
	}
	if s.current != nil && s.current.account == accountID {
		step = s.current.step
	}
	if export.State == accounts.ExportReady && !s.Now().Before(export.ExpiresAt) { // 到期了、还没清到
		export.State = accounts.ExportExpired
	}
	return export, step, true, nil
}

// File 打开做好的那一份（用完要关）；没有时报 ErrNone。
func (s *Service) File(ctx context.Context, accountID string) (*os.File, accounts.DataExport, error) {
	export, _, ok, err := s.Of(ctx, accountID)
	if err != nil {
		return nil, export, err
	}
	if !ok || export.State != accounts.ExportReady {
		return nil, export, ErrNone
	}
	file, err := os.Open(filepath.Join(s.Dir, fileName(export.ID)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, export, ErrNone
	}
	return file, export, err
}

// Discard 不要了：在做的停下，做好的连文件删掉（注销账号、彻底删账号时也用）。没有时什么都不做。
func (s *Service) Discard(ctx context.Context, accountID string) error {
	s.mu.Lock()
	job := s.current
	s.mu.Unlock()
	if job != nil && job.account == accountID {
		job.cancel()
		select {
		case <-job.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	export, ok, err := s.Records.ExportOf(ctx, accountID)
	if err != nil || !ok {
		return err
	}
	if err := removeFile(filepath.Join(s.Dir, fileName(export.ID))); err != nil {
		return err
	}
	return s.Records.RemoveExport(ctx, accountID)
}

func removeFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func newID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
