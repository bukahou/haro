package accounts

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"
)

// joinedAccount 是一个带邀请码登录进来、有令牌和一台终端的账号。
func joinedAccount(t *testing.T, store *Store, admin Account, subject string) (Account, TokenPair, string) {
	t.Helper()
	ctx := t.Context()
	_, code, err := store.CreateInvite(ctx, admin.ID, "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	account, err := store.ResolveLogin(ctx, subject, subject, code)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := store.IssueTokens(ctx, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	started, err := store.StartRegistration(ctx, "客厅", "1", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PairRegistration(ctx, account.ID, started.Code); err != nil {
		t.Fatal(err)
	}
	return account, pair, started.PollToken
}

// 自己注销：原来的登录、终端马上用不了；用原来的方式登录回来只认出「正在注销」，令牌换得了新的；管理员恢复不了他自己注销的；撤销以后照常用，
// 终端要重新配对；到期以后撤销不了、当成停用，照原来的彻底删。管理员不能注销自己。
func TestCloseAndReopen(t *testing.T) {
	store, ctx := openTest(t), t.Context()
	admin, err := store.EnsureAdmin(ctx, testAdmin)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	store.now = func() time.Time { return now }
	mom, old, _ := joinedAccount(t, store, admin, "sub-mom")
	dad, dadToken, _ := joinedAccount(t, store, admin, "sub-dad")

	if _, err := store.CloseAccount(ctx, admin.ID, nil); !errors.Is(err, ErrIsAdmin) {
		t.Errorf("管理员注销自己：%v", err)
	}
	closed, err := store.CloseAccount(ctx, mom.ID, []string{"connectors"})
	if err != nil || !closed.ClosedByOwner || closed.DeletionDueAt.Sub(now).Round(time.Hour) != DeletionGrace || !slices.Equal(closed.ClosingSteps, []string{"connectors"}) {
		t.Fatalf("%+v %v", closed, err)
	}
	if _, err := store.CloseAccount(ctx, mom.ID, nil); !errors.Is(err, ErrAccountState) {
		t.Errorf("再注销一次：%v", err)
	}
	for voice, want := range map[string]bool{VoiceprintNameOf(mom.OwnerPerson): true, VoiceprintNameOf(dad.OwnerPerson): false, "主人": false} {
		if store.OwnerForgotten(ctx, voice) != want {
			t.Errorf("%s：声音还认不认应是 %v", voice, !want)
		}
	}
	if _, err := store.Authenticate(ctx, old.AccessToken); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("原来的令牌：%v", err)
	}
	if _, err := store.Refresh(ctx, old.RefreshToken); err == nil {
		t.Error("原来的令牌换不了新的")
	}
	if left, err := store.TerminalsOf(ctx, mom.ID); err != nil || len(left) != 0 {
		t.Errorf("终端解绑：%v %v", left, err)
	}
	if _, err := store.Enable(ctx, mom.ID); !errors.Is(err, ErrAccountState) {
		t.Errorf("管理员恢复不了他自己注销的：%v", err)
	}
	if left, err := store.TerminalsOf(ctx, dad.ID); err != nil || len(left) != 1 {
		t.Errorf("别人的终端还在：%v %v", left, err)
	}
	if _, err := store.Authenticate(ctx, dadToken.AccessToken); err != nil {
		t.Errorf("别人的登录照旧：%v", err)
	}

	back, err := store.ResolveLogin(ctx, "sub-mom", "妈妈", "")
	if !errors.Is(err, ErrClosing) || back.ID != mom.ID {
		t.Fatalf("登录回来：%+v %v", back, err)
	}
	pair, err := store.IssueTokens(ctx, back.ID)
	if err != nil {
		t.Fatal(err)
	}
	if known, err := store.Authenticate(ctx, pair.AccessToken); !errors.Is(err, ErrClosing) || known.ID != mom.ID {
		t.Errorf("认得出是谁、说得出正在注销：%+v %v", known, err)
	}
	if pair, err = store.Refresh(ctx, pair.RefreshToken); err != nil {
		t.Errorf("令牌换得了新的：%v", err)
	}
	reopened, err := store.ReopenAccount(ctx, mom.ID)
	if store.OwnerForgotten(ctx, VoiceprintNameOf(mom.OwnerPerson)) {
		t.Error("撤销以后声音接着认")
	}
	if err != nil || reopened.Status != StatusActive || reopened.ClosedByOwner || !reopened.DeletionDueAt.IsZero() || len(reopened.ClosingSteps) != 0 {
		t.Fatalf("撤销：%+v %v", reopened, err)
	}
	if _, err := store.Authenticate(ctx, pair.AccessToken); err != nil {
		t.Errorf("撤销以后接着用：%v", err)
	}
	if _, err := store.ReopenAccount(ctx, mom.ID); !errors.Is(err, ErrAccountState) {
		t.Errorf("没在注销的：%v", err)
	}

	if _, err := store.CloseAccount(ctx, mom.ID, nil); err != nil {
		t.Fatal(err)
	}
	if due, err := store.DueForDeletion(ctx); err != nil || len(due) != 0 {
		t.Errorf("还没到期：%v %v", due, err)
	}
	now = now.Add(DeletionGrace)
	if _, err := store.ReopenAccount(ctx, mom.ID); !errors.Is(err, ErrAccountState) {
		t.Errorf("到期了：%v", err)
	}
	if _, err := store.ResolveLogin(ctx, "sub-mom", "妈妈", ""); !errors.Is(err, ErrDisabled) {
		t.Errorf("到期了再登录：%v", err)
	}
	if due, err := store.DueForDeletion(ctx); err != nil || len(due) != 1 || due[0].ID != mom.ID {
		t.Errorf("到期的：%v %v", due, err)
	}
	// 管理员又点删除：照旧是他自己注销的，到期时间不变；管理员恢复不了，他自己还能撤销，声音照旧不认
	if _, err := store.CloseAccount(ctx, dad.ID, []string{"connectors"}); err != nil {
		t.Fatal(err)
	}
	due := now.Add(DeletionGrace).Truncate(time.Second).UTC()
	now = now.Add(24 * time.Hour)
	if taken, err := store.ScheduleDeletion(ctx, dad.ID); err != nil || !taken.ClosedByOwner || !taken.DeletionDueAt.Equal(due) || len(taken.ClosingSteps) != 1 {
		t.Errorf("管理员又删了一次：%+v %v", taken, err)
	}
	for name, press := range map[string]func(context.Context, string) (Account, error){"恢复": store.Enable, "同意": store.Approve, "停用": store.Disable} {
		if _, err := press(ctx, dad.ID); !errors.Is(err, ErrAccountState) {
			t.Errorf("管理员点%s：%v", name, err)
		}
	}
	if !store.OwnerForgotten(ctx, VoiceprintNameOf(dad.OwnerPerson)) {
		t.Error("声音照旧不认")
	}
	if back, err := store.ReopenAccount(ctx, dad.ID); err != nil || back.Status != StatusActive {
		t.Errorf("他自己还能撤销：%+v %v", back, err)
	}
	// 管理员删的那种：自己撤销不了，管理员能撤销
	if _, err := store.ScheduleDeletion(ctx, dad.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReopenAccount(ctx, dad.ID); !errors.Is(err, ErrAccountState) {
		t.Errorf("管理员删的自己撤销不了：%v", err)
	}
	if back, err := store.Enable(ctx, dad.ID); err != nil || back.Status != StatusActive {
		t.Errorf("管理员撤销删除：%+v %v", back, err)
	}
}

// 退回旧程序时，管理员把自己注销的恢复了（旧程序不认得 closed_by_owner，写的是它原来那一句），再升回来：账号照常用，声音认得，没做完的几件不再做；
// 之后管理员停用、删除，都算管理员的。
func TestRestoredByOldProgram(t *testing.T) {
	store, ctx := openTest(t), t.Context()
	admin, err := store.EnsureAdmin(ctx, testAdmin)
	if err != nil {
		t.Fatal(err)
	}
	restored := func(subject string) Account {
		t.Helper()
		account, _, _ := joinedAccount(t, store, admin, subject)
		if _, err := store.CloseAccount(ctx, account.ID, []string{"connectors"}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`UPDATE accounts SET status = 'active', disabled_at = NULL, deletion_due_at = NULL, erasure_failing_since = NULL, erasure_blocked_by = '[]' WHERE id = ?`, account.ID); err != nil {
			t.Fatal(err)
		}
		return account
	}
	mom, dad, kid := restored("sub-mom"), restored("sub-dad"), restored("sub-kid")
	if got, err := store.ByID(ctx, mom.ID); err != nil || got.ClosedByOwner || got.Status != StatusActive {
		t.Errorf("%+v %v", got, err)
	}
	if store.OwnerForgotten(ctx, VoiceprintNameOf(mom.OwnerPerson)) {
		t.Error("声音要认得")
	}
	if left, err := store.unfinishedClosings(ctx); err != nil || len(left) != 0 {
		t.Errorf("没做完的几件不再做：%v %v", left, err)
	}
	if off, err := store.Disable(ctx, mom.ID); err != nil || off.ClosedByOwner || len(off.ClosingSteps) != 0 {
		t.Errorf("管理员停用：%+v %v", off, err)
	}
	if on, err := store.Enable(ctx, mom.ID); err != nil || on.Status != StatusActive {
		t.Errorf("管理员恢复：%+v %v", on, err)
	}
	if gone, err := store.ScheduleDeletion(ctx, dad.ID); err != nil || gone.ClosedByOwner || len(gone.ClosingSteps) != 0 {
		t.Errorf("管理员删除：%+v %v", gone, err)
	}
	// 旧程序里恢复以后又停用的
	if _, err := store.db.Exec(`UPDATE accounts SET status = 'disabled', disabled_at = 1 WHERE id = ?`, kid.ID); err != nil {
		t.Fatal(err)
	}
	if on, err := store.Enable(ctx, kid.ID); err != nil || on.Status != StatusActive || on.ClosedByOwner {
		t.Errorf("旧程序里停用的：%+v %v", on, err)
	}
	// 配成管理员的：以前注销、删除留下的不算了，以后不当管理员也不会到期删
	if _, err := store.CloseAccount(ctx, kid.ID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE accounts SET subject = subject || '-old' WHERE id = ?`, admin.ID); err != nil {
		t.Fatal(err)
	}
	promoted, err := store.EnsureAdmin(ctx, Admin{Subject: "sub-kid", DisplayName: "孩子", Person: kid.OwnerPerson, GuestPerson: kid.GuestPerson})
	if err != nil || promoted.ClosedByOwner || !promoted.DeletionDueAt.IsZero() || promoted.Role != RoleAdmin {
		t.Errorf("%+v %v", promoted, err)
	}
}

// 管理员没有要改的时候，启动不写账号库：盘满了也起得来。
func TestEnsureAdminWritesOnlyWhenNeeded(t *testing.T) {
	store, ctx := openTest(t), t.Context()
	if _, err := store.EnsureAdmin(ctx, testAdmin); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`CREATE TRIGGER full BEFORE UPDATE ON accounts BEGIN SELECT RAISE(FAIL, '盘满了'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnsureAdmin(ctx, testAdmin); err != nil {
		t.Error(err)
	}
}

// 注销要做的几件：一件没成不耽误别的，没成的留着、起来接着做，做成的不再做；撤销以后不再做。
func TestCloserFinishesItsSteps(t *testing.T) {
	store, ctx := openTest(t), t.Context()
	admin, err := store.EnsureAdmin(ctx, testAdmin)
	if err != nil {
		t.Fatal(err)
	}
	mom, _, _ := joinedAccount(t, store, admin, "sub-mom")
	ran, failing := map[string]int{}, true
	step := func(name string, err func() error) ClosingStep {
		return ClosingStep{Name: name, Run: func(_ context.Context, account Account) error {
			if account.ID != mom.ID {
				t.Errorf("%s 做到了 %s 头上", name, account.ID)
			}
			ran[name]++
			return err()
		}}
	}
	fine := func() error { return nil }
	closer := &Closer{Store: store, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Steps: []ClosingStep{
		step("connectors", func() error {
			if failing {
				return errors.New("连不上")
			}
			return nil
		}), step("research", fine)}}
	account, err := closer.Close(ctx, mom.ID)
	if err != nil || !slices.Equal(account.ClosingSteps, []string{"connectors"}) || ran["research"] != 1 {
		t.Fatalf("没成的留着：%+v %v %v", account.ClosingSteps, ran, err)
	}
	failing = false
	if err := closer.resume(ctx); err != nil || ran["connectors"] != 2 || ran["research"] != 1 {
		t.Errorf("接着做没做成的：%v %v", ran, err)
	}
	if err := closer.resume(ctx); err != nil || ran["connectors"] != 2 {
		t.Errorf("都做完了：%v %v", ran, err)
	}
	failing = true
	if _, err := closer.Reopen(ctx, mom.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := closer.Close(ctx, mom.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := closer.Reopen(ctx, mom.ID); err != nil {
		t.Fatal(err)
	}
	before := ran["connectors"]
	if err := closer.resume(ctx); err != nil || ran["connectors"] != before {
		t.Errorf("撤销以后不再做：%v %v", ran, err)
	}
}

// 账号一改好就断开它的终端，不等对方作废授权那些慢的。
func TestClosingDisconnectsBeforeTheSlowSteps(t *testing.T) {
	store, ctx := openTest(t), t.Context()
	admin, err := store.EnsureAdmin(ctx, testAdmin)
	if err != nil {
		t.Fatal(err)
	}
	mom, _, _ := joinedAccount(t, store, admin, "sub-mom")
	var order []string
	closer := &Closer{Store: store, Logger: slog.New(slog.DiscardHandler),
		Closed: func(id string) {
			if account, err := store.ByID(ctx, id); err != nil || id != mom.ID || account.Status != StatusDisabled {
				t.Errorf("账号要先改好：%+v %v", account, err)
			}
			order = append(order, "断开")
		},
		Steps: []ClosingStep{{Name: "慢的", Run: func(context.Context, Account) error { order = append(order, "慢的"); return nil }}}}
	if _, err := closer.Close(ctx, admin.ID); !errors.Is(err, ErrIsAdmin) || len(order) != 0 {
		t.Fatalf("没注销成的不断开：%v %v", order, err)
	}
	if _, err := closer.Close(ctx, mom.ID); err != nil || !slices.Equal(order, []string{"断开", "慢的"}) {
		t.Errorf("%v %v", order, err)
	}
}
