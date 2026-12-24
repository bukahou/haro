package dataexport

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/accounts"
)

// fakeSource 写 write 给的内容。
type fakeSource func(ctx context.Context, account accounts.Account, archive *Archive) error

func (f fakeSource) WriteExport(ctx context.Context, account accounts.Account, _ string, archive *Archive) error {
	return f(ctx, account, archive)
}

type exportRig struct {
	service *Service
	store   *accounts.Store
	mom     accounts.Account
	dad     accounts.Account
	now     time.Time
	free    int64
	told    chan accounts.DataExport
	options Options
}

func newExportRig(t *testing.T, source Source) *exportRig {
	t.Helper()
	store, err := accounts.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	admin, err := store.EnsureAdmin(t.Context(), accounts.Admin{Subject: "s", DisplayName: "主人", Person: "主人"})
	if err != nil {
		t.Fatal(err)
	}
	join := func(subject string) accounts.Account {
		_, code, err := store.CreateInvite(t.Context(), admin.ID, "", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		account, err := store.ResolveLogin(t.Context(), subject, subject, code)
		if err != nil {
			t.Fatal(err)
		}
		return account
	}
	rig := &exportRig{store: store, mom: join("mom"), dad: join("dad"), now: time.Now(), free: 10 << 30, told: make(chan accounts.DataExport, 9)}
	rig.options = Options{Dir: filepath.Join(t.TempDir(), "exports"), Records: store, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Size: func(context.Context, accounts.Account) (int64, error) { return 1 << 20, nil }, Tell: func(export accounts.DataExport) { rig.told <- export },
		Free: func(string) (int64, error) { return rig.free, nil }, Now: func() time.Time { return rig.now }}
	rig.open(t, source)
	return rig
}

func (rig *exportRig) open(t *testing.T, source Source) {
	t.Helper()
	service := Open(t.Context(), rig.options)
	service.UseSource(source)
	t.Cleanup(func() { _ = service.Close() })
	rig.service = service
}

func (rig *exportRig) wait(t *testing.T) accounts.DataExport {
	t.Helper()
	select {
	case export := <-rig.told:
		return export
	case <-time.After(5 * time.Second):
		t.Fatal("没有做完")
		return accounts.DataExport{}
	}
}

func (rig *exportRig) files(t *testing.T) (names []string) {
	t.Helper()
	entries, err := os.ReadDir(rig.options.Dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		names = append(names, filepath.Ext(entry.Name()))
	}
	return names
}

// 做好了告诉他、只有他取得到，满一天删掉；做新的时候旧的删掉；不要了的连文件删掉。
func TestExportLifetime(t *testing.T) {
	ctx := t.Context()
	rig := newExportRig(t, fakeSource(func(_ context.Context, account accounts.Account, archive *Archive) error {
		return archive.JSON("a.json", account.DisplayName)
	}))
	if _, _, err := rig.service.File(ctx, rig.mom.ID); !errors.Is(err, ErrNone) {
		t.Errorf("没做过：%v", err)
	}
	if _, err := rig.service.Start(ctx, rig.mom, "zh"); err != nil {
		t.Fatal(err)
	}
	if done := rig.wait(t); done.State != accounts.ExportReady || done.Bytes == 0 || done.ExpiresAt.Sub(rig.now) != KeepFor {
		t.Fatalf("%+v", done)
	}
	file, _, err := rig.service.File(ctx, rig.mom.ID)
	if err != nil {
		t.Fatal(err)
	}
	info, _ := file.Stat()
	reader, err := zip.NewReader(file, info.Size())
	if err != nil || len(reader.File) != 1 || reader.File[0].Name != "a.json" {
		t.Fatalf("%v %v", reader, err)
	}
	_ = file.Close()
	if _, _, err := rig.service.File(ctx, rig.dad.ID); !errors.Is(err, ErrNone) {
		t.Errorf("别人的：%v", err)
	}
	if _, err := rig.service.Start(ctx, rig.mom, "zh"); err != nil {
		t.Fatal(err)
	}
	rig.wait(t)
	if files := rig.files(t); !slices.Equal(files, []string{".zip"}) {
		t.Errorf("旧的删掉了：%v", files)
	}
	rig.now = rig.now.Add(KeepFor)
	if _, _, err := rig.service.File(ctx, rig.mom.ID); !errors.Is(err, ErrNone) {
		t.Errorf("到期了、还没清到：%v", err)
	}
	if err := rig.service.clean(ctx); err != nil || len(rig.files(t)) != 0 {
		t.Errorf("到期删文件：%v %v", rig.files(t), err)
	}
	if export, _, ok, err := rig.service.Of(ctx, rig.mom.ID); err != nil || !ok || export.State != accounts.ExportExpired {
		t.Errorf("%+v %v", export, err)
	}
	if err := rig.service.Discard(ctx, rig.mom.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, _ := rig.service.Of(ctx, rig.mom.ID); ok {
		t.Error("不要了：记录也没有了")
	}
}

// 一次只做一份：自己的在做、别人的在做各有说法；做到一半不要了的停下、不留文件、不告诉；中途停机的下次启动记成没做成、告诉他。
func TestOneExportAtATime(t *testing.T) {
	ctx, entered := t.Context(), make(chan struct{}, 4)
	hanging := fakeSource(func(ctx context.Context, _ accounts.Account, archive *Archive) error {
		if _, err := archive.Create("a"); err != nil {
			return err
		}
		archive.Step("images")
		entered <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	})
	rig := newExportRig(t, hanging)
	if _, err := rig.service.Start(ctx, rig.mom, "zh"); err != nil {
		t.Fatal(err)
	}
	<-entered
	if _, err := rig.service.Start(ctx, rig.mom, "zh"); !errors.Is(err, ErrRunning) {
		t.Errorf("自己的在做：%v", err)
	}
	if _, err := rig.service.Start(ctx, rig.dad, "zh"); !errors.Is(err, ErrBusy) {
		t.Errorf("别人的在做：%v", err)
	}
	if export, step, _, _ := rig.service.Of(ctx, rig.mom.ID); export.State != accounts.ExportRunning || step != "images" {
		t.Errorf("做到哪了：%+v %s", export, step)
	}
	if err := rig.service.clean(ctx); err != nil || len(rig.files(t)) != 1 {
		t.Errorf("清理不动正在写的：%v %v", rig.files(t), err)
	}
	if err := rig.service.Discard(ctx, rig.mom.ID); err != nil || len(rig.files(t)) != 0 {
		t.Errorf("不要了：%v %v", rig.files(t), err)
	}
	if _, err := rig.service.Start(ctx, rig.dad, "zh"); err != nil {
		t.Fatalf("空出来了：%v", err)
	}
	<-entered
	if err := rig.service.Close(); err != nil || len(rig.told) != 0 {
		t.Errorf("停机：%v，告诉了 %d 次", err, len(rig.told))
	}
	if err := os.WriteFile(filepath.Join(rig.options.Dir, "x.part"), nil, 0o600); err != nil { // 断电留下的
		t.Fatal(err)
	}
	rig.open(t, hanging)
	if told := rig.wait(t); told.AccountID != rig.dad.ID || told.State != accounts.ExportFailed || told.Problem != ProblemInterrupted || len(rig.files(t)) != 0 {
		t.Errorf("重启以后：%+v %v", told, rig.files(t))
	}
}

// 盘不够：开始以前就说要多少、有多少，不做一半；做的时候盘被别的占满了、超过一份的上限的停下，不留文件，说得出原因。
func TestExportSpace(t *testing.T) {
	ctx := t.Context()
	big := fakeSource(func(_ context.Context, _ accounts.Account, archive *Archive) error {
		return archive.Copy("big", io.LimitReader(zeroes{}, 64<<20), time.Now())
	})
	rig := newExportRig(t, big)
	rig.free = reserve + 1000
	var space *SpaceError
	if _, err := rig.service.Start(ctx, rig.mom, "zh"); !errors.As(err, &space) || space.Need != 1<<20 || space.Have != 1000 {
		t.Fatalf("先说不够：%v", err)
	}
	if _, _, ok, _ := rig.service.Of(ctx, rig.mom.ID); ok {
		t.Error("没开始的不留记录")
	}
	rig.free = 10 << 30
	calls := 0
	rig.options.Free = func(string) (int64, error) {
		if calls++; calls > 3 {
			return reserve - 1, nil
		}
		return 10 << 30, nil
	}
	rig.open(t, big)
	if _, err := rig.service.Start(ctx, rig.mom, "zh"); err != nil {
		t.Fatal(err)
	}
	if done := rig.wait(t); done.State != accounts.ExportFailed || done.Problem != ProblemNoSpace || len(rig.files(t)) != 0 {
		t.Errorf("做到一半不够了：%+v %v", done, rig.files(t))
	}
	archive := newArchive(ctx, io.Discard, 1<<20, func() (int64, error) { return 10 << 30, nil }, 0, func(string) {})
	if err := archive.Copy("big", io.LimitReader(zeroes{}, 4<<20), time.Now()); !errors.Is(err, ErrTooLarge) {
		t.Errorf("超过一份的上限：%v", err)
	}
}

type zeroes struct{}

func (zeroes) Read(p []byte) (int, error) { return len(p), nil }

// 压缩包里的文件名出不了那个目录、不重名；别人起的名字去掉路径、哪个系统都解得开。
func TestNames(t *testing.T) {
	archive := newArchive(t.Context(), io.Discard, 1<<20, func() (int64, error) { return 10 << 30, nil }, 0, func(string) {})
	for _, name := range []string{"", "/etc/passwd", "../a", "a/../../b", `a\b`, "c:/a", "a//b", "..", "a/.."} {
		if _, err := archive.Create(name); err == nil {
			t.Errorf("%q 应不收", name)
		}
	}
	if _, err := archive.Create("a/B.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Create("a/b.txt"); err == nil {
		t.Error("重名（只差大小写，有的系统是同一个）")
	}
	for given, want := range map[string]string{"../../etc/passwd": "_.._etc_passwd", "合同.pdf": "合同.pdf", "a\x00b\n.txt": "a_b_.txt", "..": "", " . ": "", "???": "", "合同\u202efdp.exe": "合同_fdp.exe", "a.": "a"} {
		if got := FileName(given); got != want {
			t.Errorf("%q → %q，应是 %q", given, got, want)
		}
	}
	if long := FileName(strings.Repeat("长", 300) + ".pdf"); len([]rune(long)) > maxNameRunes || !strings.HasSuffix(long, ".pdf") {
		t.Errorf("%q", long)
	}
}

// failingRecords 写不进去（盘满了）的库。
type failingRecords struct {
	*accounts.Store
	full *bool
}

func (f failingRecords) SaveExport(ctx context.Context, export accounts.DataExport) error {
	if *f.full {
		return errors.New("盘满了")
	}
	return f.Store.SaveExport(ctx, export)
}

// 上次停机时没做完的：库写不进去、文件删不掉、目录建不了，服务照样起得来；半份的先删掉腾地方，之后清理时再记成没做成、告诉他。
func TestInterruptedExportNeverBlocksStartup(t *testing.T) {
	ctx := t.Context()
	rig := newExportRig(t, fakeSource(func(context.Context, accounts.Account, *Archive) error { return nil }))
	interrupted := accounts.DataExport{AccountID: rig.mom.ID, ID: "half", State: accounts.ExportRunning, Language: "zh", CreatedAt: rig.now}
	if err := rig.store.SaveExport(ctx, interrupted); err != nil {
		t.Fatal(err)
	}
	half := func() {
		t.Helper()
		if err := os.WriteFile(filepath.Join(rig.options.Dir, partName("half")), []byte("半份"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	half()
	full := true
	rig.options.Records = failingRecords{rig.store, &full}
	rig.open(t, nil)
	if files := rig.files(t); len(files) != 0 {
		t.Errorf("写不进库也先把半份删掉：%v", files)
	}
	full = false
	if err := rig.service.clean(ctx); err != nil {
		t.Fatal(err)
	}
	if told := rig.wait(t); told.State != accounts.ExportFailed || told.Problem != ProblemInterrupted {
		t.Errorf("补上：%+v", told)
	}
	if export, _, _, _ := rig.service.Of(ctx, rig.mom.ID); export.State != accounts.ExportFailed {
		t.Errorf("%+v", export)
	}

	if os.Getuid() != 0 { // 目录动不了（root 不受权限管）
		half()
		if err := os.Chmod(rig.options.Dir, 0o500); err != nil {
			t.Fatal(err)
		}
		rig.open(t, nil)
		if len(rig.files(t)) != 1 {
			t.Fatal("这一步要删不掉")
		}
		_ = os.Chmod(rig.options.Dir, 0o700)
	}
	rig.options.Dir = filepath.Join(rig.options.Dir, partName("half"), "exports")
	if err := os.WriteFile(filepath.Dir(rig.options.Dir), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rig.open(t, nil) // 目录建不了
	if _, err := rig.service.Start(ctx, rig.mom, "zh"); err == nil {
		t.Error("建不了目录：照实说做不了")
	}
}
