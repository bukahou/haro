package accounts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// 邀请码：带着有效的码登录 = 正常账号（来源 = 邀请），码用过了；再用、撤销了的、过期的、写错的都不行且不建账号；
// 见过的人带码不用掉；码只存 SHA-256（手输的小写、不带「-」也认）。
func TestInvites(t *testing.T) {
	store := openTest(t)
	ctx := context.Background()
	admin, _ := store.EnsureAdmin(ctx, testAdmin)
	now := time.Now()
	store.now = func() time.Time { return now }
	invite, code, err := store.CreateInvite(ctx, admin.ID, "给妈妈", 48*time.Hour)
	if err != nil || len(code) != 14 || invite.Status(now) != InviteUnused {
		t.Fatalf("生成：%+v %q %v", invite, code, err)
	}
	typed := strings.ToLower(strings.ReplaceAll(code, "-", ""))
	joined, err := store.ResolveLogin(ctx, "sub-mom", "妈妈", typed)
	if err != nil || joined.Status != StatusActive || joined.JoinedVia != JoinedViaInvite {
		t.Fatalf("带码登录：%+v %v", joined, err)
	}
	if again, err := store.ResolveLogin(ctx, "sub-mom", "妈妈", code); err != nil || again.ID != joined.ID {
		t.Errorf("见过的人带码：%+v %v", again, err)
	}
	if _, err := store.ResolveLogin(ctx, "sub-other", "别人", code); !errors.Is(err, ErrInviteInvalid) {
		t.Errorf("用过的码：%v", err)
	}
	if _, err := store.BySubject(ctx, "sub-other"); !errors.Is(err, ErrNotFound) {
		t.Errorf("无效的码不建账号：%v", err)
	}
	revoked, revokedCode, _ := store.CreateInvite(ctx, admin.ID, "", time.Hour)
	if err := store.RevokeInvite(ctx, revoked.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.RevokeInvite(ctx, revoked.ID); !errors.Is(err, ErrInviteNotFound) {
		t.Errorf("撤销两次：%v", err)
	}
	if _, err := store.ResolveLogin(ctx, "sub-other", "别人", revokedCode); !errors.Is(err, ErrInviteInvalid) {
		t.Errorf("撤销了的码：%v", err)
	}
	_, expiring, _ := store.CreateInvite(ctx, admin.ID, "", time.Hour)
	store.now = func() time.Time { return now.Add(2 * time.Hour) }
	if _, err := store.ResolveLogin(ctx, "sub-other", "别人", expiring); !errors.Is(err, ErrInviteInvalid) {
		t.Errorf("过期的码：%v", err)
	}
	if _, _, err := store.CreateInvite(ctx, admin.ID, "", MaxInviteTTL+time.Hour); err == nil {
		t.Error("有效期太长应报错")
	}
	invites, _ := store.Invites(ctx)
	statuses := map[string]int{}
	for _, each := range invites {
		statuses[each.Status(store.now())]++
		if each.Status(store.now()) == InviteUsed && each.UsedBy != joined.ID {
			t.Errorf("用的人：%+v", each)
		}
	}
	if statuses[InviteUsed] != 1 || statuses[InviteRevoked] != 1 || statuses[InviteExpired] != 1 {
		t.Errorf("状态：%v", statuses)
	}
}

// 批准、停用（令牌作废）、恢复、软删除（到期时间）、撤销删除；管理员停用、删除不了；状态不对的报 ErrAccountState。
func TestManageAccounts(t *testing.T) {
	store := openTest(t)
	ctx := context.Background()
	admin, _ := store.EnsureAdmin(ctx, testAdmin)
	if _, err := store.ResolveLogin(ctx, "sub-guest", "客人", ""); !errors.Is(err, ErrPendingApproval) {
		t.Fatal(err)
	}
	guest, _ := store.BySubject(ctx, "sub-guest")
	if _, err := store.Enable(ctx, guest.ID); !errors.Is(err, ErrAccountState) {
		t.Errorf("在等的不能恢复：%v", err)
	}
	approved, err := store.Approve(ctx, guest.ID)
	if err != nil || approved.Status != StatusActive {
		t.Fatalf("批准：%+v %v", approved, err)
	}
	if _, err := store.Approve(ctx, guest.ID); !errors.Is(err, ErrAccountState) {
		t.Errorf("批准两次：%v", err)
	}
	pair, _ := store.IssueTokens(ctx, guest.ID)
	if _, err := store.Disable(ctx, guest.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Authenticate(ctx, pair.AccessToken); err == nil {
		t.Error("停用后令牌应作废")
	}
	if _, err := store.Refresh(ctx, pair.RefreshToken); err == nil {
		t.Error("停用后刷新令牌应作废")
	}
	if enabled, err := store.Enable(ctx, guest.ID); err != nil || enabled.Status != StatusActive {
		t.Errorf("恢复：%+v %v", enabled, err)
	}
	now := time.Now()
	store.now = func() time.Time { return now }
	deleted, err := store.ScheduleDeletion(ctx, guest.ID)
	if err != nil || deleted.Status != StatusDisabled || !deleted.DeletionDueAt.Equal(now.Add(DeletionGrace).Truncate(time.Second).UTC()) {
		t.Fatalf("软删除：%+v %v", deleted, err)
	}
	store.now = func() time.Time { return now.Add(time.Hour) }
	if again, _ := store.ScheduleDeletion(ctx, guest.ID); !again.DeletionDueAt.Equal(deleted.DeletionDueAt) {
		t.Errorf("再删一次不改到期时间：%v", again.DeletionDueAt)
	}
	if restored, err := store.Enable(ctx, guest.ID); err != nil || !restored.DeletionDueAt.IsZero() || restored.Status != StatusActive {
		t.Errorf("撤销删除：%+v %v", restored, err)
	}
	for name, change := range map[string]func(context.Context, string) (Account, error){"停用": store.Disable, "删除": store.ScheduleDeletion} {
		if _, err := change(ctx, admin.ID); !errors.Is(err, ErrIsAdmin) {
			t.Errorf("%s管理员：%v", name, err)
		}
	}
	if _, err := store.Approve(ctx, "没有这个"); !errors.Is(err, ErrNotFound) {
		t.Errorf("没有的账号：%v", err)
	}
}

// fakeData 记下删了谁；failing 时报错。
type fakeData struct {
	erased  []string
	failing bool
	closed  bool
}

func (f *fakeData) ErasePerson(_ context.Context, person string) error {
	if f.closed {
		return fmt.Errorf("这一块关着: %w", ErrPlaceClosed)
	}
	if f.failing {
		return errors.New("盘坏了")
	}
	f.erased = append(f.erased, person)
	return nil
}

// 软删除到期才彻底删：每一处删掉本人、访客两个人，全部成了才删账号；有一处出错就留着，下次再试。
func TestPurgeDue(t *testing.T) {
	store := openTest(t)
	ctx := context.Background()
	_, _ = store.EnsureAdmin(ctx, testAdmin)
	_, _ = store.ResolveLogin(ctx, "sub-guest", "客人", "")
	guest, _ := store.BySubject(ctx, "sub-guest")
	now := time.Now()
	store.now = func() time.Time { return now }
	if _, err := store.ScheduleDeletion(ctx, guest.ID); err != nil {
		t.Fatal(err)
	}
	good, bad := &fakeData{}, &fakeData{failing: true}
	purger := Purger{Store: store, Data: []NamedData{{Name: "好的", Data: good}, {Name: "坏的", Data: bad}},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if err := purger.PurgeDue(ctx); err != nil || len(good.erased) != 0 {
		t.Errorf("没到期：%v %v", err, good.erased)
	}
	store.now = func() time.Time { return now.Add(DeletionGrace + time.Minute) }
	if err := purger.PurgeDue(ctx); err == nil {
		t.Error("有一处出错应报错")
	}
	if _, err := store.ByID(ctx, guest.ID); err != nil {
		t.Errorf("出错时账号留着：%v", err)
	}
	bad.failing = false
	good.erased = nil
	if err := purger.PurgeDue(ctx); err != nil {
		t.Fatal(err)
	}
	if len(good.erased) != 2 || good.erased[0] != guest.OwnerPerson || good.erased[1] != guest.GuestPerson || len(bad.erased) != 2 {
		t.Errorf("删了谁：%v %v", good.erased, bad.erased)
	}
	if _, err := store.ByID(ctx, guest.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("账号应删掉：%v", err)
	}
}

// 彻底删除没成：记下从什么时候起、卡在哪几处（关着的和出错的分得开），连着几天没成才让管理员看到；起点不随每天重试往后挪；
// 撤销删除就清掉，删成了就没有这个账号了。
func TestErasureOverdue(t *testing.T) {
	store := openTest(t)
	ctx := t.Context()
	_, _ = store.EnsureAdmin(ctx, testAdmin)
	_, _ = store.ResolveLogin(ctx, "sub-guest", "客人", "")
	guest, _ := store.BySubject(ctx, "sub-guest")
	now := time.Now().Truncate(time.Second)
	store.now = func() time.Time { return now }
	schedule := func() {
		t.Helper()
		if _, err := store.ScheduleDeletion(ctx, guest.ID); err != nil {
			t.Fatal(err)
		}
		now = now.Add(DeletionGrace)
	}
	good, bad, closed := &fakeData{}, &fakeData{failing: true}, &fakeData{closed: true}
	purger := Purger{Store: store, Data: []NamedData{{"好的", good}, {"坏的", bad}, {"关着的", closed}}, Logger: slog.New(slog.DiscardHandler)}
	overdue := func() []Account {
		t.Helper()
		list, err := store.OverdueErasures(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return list
	}
	schedule()
	since := now
	for day := range 3 {
		if err := purger.PurgeDue(ctx); err == nil {
			t.Fatal("没删成应报错")
		}
		if got := overdue(); (len(got) == 1) != (day == 2) {
			t.Errorf("第 %d 天：%d 个", day+1, len(got))
		}
		now = now.Add(24 * time.Hour)
	}
	got := overdue()
	if len(got) != 1 || got[0].ID != guest.ID || !got[0].ErasureFailingSince.Equal(since) || !got[0].ErasureOverdue(now) ||
		!slices.Equal(got[0].ErasureBlockedBy, []BlockedPlace{{Place: "坏的"}, {Place: "关着的", Closed: true}}) {
		t.Fatalf("应写着从哪天起、哪几处：%+v", got)
	}
	if enabled, err := store.Enable(ctx, guest.ID); err != nil || !enabled.ErasureFailingSince.IsZero() || len(enabled.ErasureBlockedBy) != 0 || len(overdue()) != 0 {
		t.Errorf("撤销删除以后不该还写着：%+v %v", enabled, err)
	}
	schedule()
	_ = purger.PurgeDue(ctx)
	bad.failing, closed.closed = false, false
	now = now.Add(ErasureOverdueAfter)
	if err := purger.PurgeDue(ctx); err != nil || len(overdue()) != 0 {
		t.Errorf("删成了就没有了：%v", err)
	}
}

// 旧库升级：原来的账号都在，没有「没删成」这回事。
func TestUpgradeAddsErasureColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.db")
	old := fstest.MapFS{}
	names, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if data, err := migrationFiles.ReadFile(name); err != nil {
			t.Fatal(err)
		} else if name < "migrations/00006" {
			old[name] = &fstest.MapFile{Data: data}
		}
	}
	db, err := sqliteschema.Open(t.Context(), path, old, sqliteschema.Options{ForeignKeys: true, VersionTable: versionTable})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO accounts (id, subject, display_name, role, status, joined_via, owner_person, guest_person, created_at, deletion_due_at)
		VALUES ('a1', 's1', '客人', 'member', 'disabled', 'invite', 'account:a1', 'account:a1/guest', 1795000000, 1796000000)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	store, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	account, err := store.ByID(t.Context(), "a1")
	if err != nil || account.DisplayName != "客人" || account.DeletionDueAt.Unix() != 1796000000 || !account.ErasureFailingSince.IsZero() || len(account.ErasureBlockedBy) != 0 {
		t.Errorf("升级后：%+v %v", account, err)
	}
	if settings, err := store.OutreachSettings(t.Context()); err != nil || len(settings) != 0 {
		t.Errorf("升级后没有人定过怎么找他：%v %v", settings, err)
	}
	if _, err := store.ReplaceOutreachSettings(t.Context(), "a1", OutreachSettings{Quiet: &QuietHours{Off: true}}); err != nil {
		t.Errorf("升级后定得了：%v", err)
	}
}

// 怎么找他的设置：存的读出来一样，没定过的项还是没定过，两个账号互不影响，彻底删账号时一起没。
func TestOutreachSettingsAreKeptPerAccount(t *testing.T) {
	ctx, store := t.Context(), openTest(t)
	account := func(name string) string {
		if _, err := store.db.Exec(`INSERT INTO accounts (id, subject, display_name, role, status, joined_via, owner_person, guest_person, created_at)
			VALUES (?, ?, ?, 'member', 'active', 'invite', ?, ?, 0)`, name, "sub-"+name, name, "account:"+name, "account:"+name+":guest"); err != nil {
			t.Fatal(err)
		}
		return name
	}
	first, second := account("a1"), account("a2")
	night := &QuietHours{Start: 22*time.Hour + 30*time.Minute, End: 8 * time.Hour}
	for id, settings := range map[string]OutreachSettings{first: {Quiet: night, Routes: map[string]string{"research": "speak"}}, second: {Quiet: &QuietHours{Off: true, Start: night.Start, End: night.End}}} {
		if _, err := store.ReplaceOutreachSettings(ctx, id, settings); err != nil {
			t.Fatal(err)
		}
	}
	all, err := store.OutreachSettings(ctx)
	if err != nil || len(all) != 2 || *all[first].Quiet != *night || all[first].Routes["research"] != "speak" || !all[second].Quiet.Off || all[second].Quiet.Start != night.Start || len(all[second].Routes) != 0 {
		t.Fatalf("读出来的：%+v %v", all, err)
	}
	silence := Silence{From: time.Unix(1000, 0).UTC(), Until: time.Unix(2000, 0).UTC()}
	if _, err := store.ReplaceOutreachSettings(ctx, first, OutreachSettings{Quiet: night, Silence: silence, Briefings: map[string]BriefingSchedule{"morning": {Off: true, Minutes: 450}}}); err != nil {
		t.Fatal(err)
	}
	if all, _ = store.OutreachSettings(ctx); all[first].Silence != silence || all[first].Briefings["morning"] != (BriefingSchedule{Off: true, Minutes: 450}) ||
		!all[second].Silence.Until.IsZero() || len(all[second].Briefings) != 0 {
		t.Errorf("临时安静、简报：%+v", all)
	}
	// 旧版改别的几项时不认识这几列：写它写的那一句，临时安静、简报还在
	if _, err := store.db.Exec(`INSERT INTO outreach_settings (account_id, quiet_off, quiet_start, quiet_end, routes, updated_at) VALUES (?, 0, 0, 60, '{}', 1)
		ON CONFLICT (account_id) DO UPDATE SET quiet_off = excluded.quiet_off, quiet_start = excluded.quiet_start, quiet_end = excluded.quiet_end, routes = excluded.routes,
		updated_at = excluded.updated_at`, first); err != nil {
		t.Fatal(err)
	}
	if all, _ = store.OutreachSettings(ctx); all[first].Silence != silence || !all[first].Briefings["morning"].Off || all[first].Quiet.End != time.Hour {
		t.Errorf("旧版改过以后：%+v", all[first])
	}
	if _, err := store.ReplaceOutreachSettings(ctx, first, OutreachSettings{}); err != nil {
		t.Fatal(err)
	}
	if all, _ = store.OutreachSettings(ctx); all[first].Quiet != nil || len(all[first].Routes) != 0 {
		t.Errorf("回到默认的又成了没定过：%+v", all[first])
	}
	if _, err := store.db.Exec(`UPDATE accounts SET status = 'disabled', deletion_due_at = 1 WHERE id = ?`, second); err != nil {
		t.Fatal(err)
	}
	if err := store.Purge(ctx, second); err != nil {
		t.Fatal(err)
	}
	if all, _ = store.OutreachSettings(ctx); len(all) != 1 {
		t.Errorf("删了的账号的设置还在：%+v", all)
	}
}

// 没单独定过上限的账号（受邀的、匿名的、库里没有的）都用默认的，定过的用自己的，去掉单独定的又回到默认的；管理员不受限。
func TestDefaultMonthlyCap(t *testing.T) {
	store := openTest(t)
	ctx := t.Context()
	admin, err := store.EnsureAdmin(ctx, testAdmin)
	if err != nil {
		t.Fatal(err)
	}
	_, code, err := store.CreateInvite(ctx, admin.ID, "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	member, err := store.ResolveLogin(ctx, "sub-member", "访客", code)
	if err != nil {
		t.Fatal(err)
	}
	capOf := func(id string) money.Amount {
		t.Helper()
		cap, err := store.MonthlyCapOf(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return cap
	}
	if got := capOf(member.ID); got != (money.Amount{}) {
		t.Errorf("没设默认的就不限：%v", got)
	}
	usual, own := money.Of(1000, "JPY"), money.Of(3000, "JPY")
	store.SetDefaultMonthlyCap(usual)
	if capOf(member.ID) != usual || capOf("nobody") != usual || capOf(admin.ID) != (money.Amount{}) {
		t.Errorf("默认的：%v %v %v", capOf(member.ID), capOf("nobody"), capOf(admin.ID))
	}
	if _, err := store.SetMonthlyCap(ctx, member.ID, own); err != nil || capOf(member.ID) != own {
		t.Errorf("单独定了的：%v %v", capOf(member.ID), err)
	}
	changed, err := store.SetMonthlyCap(ctx, member.ID, money.Amount{})
	if cap, byDefault := store.EffectiveMonthlyCap(changed); err != nil || cap != usual || !byDefault {
		t.Errorf("去掉单独定的：%v %v %v", cap, byDefault, err)
	}
}
