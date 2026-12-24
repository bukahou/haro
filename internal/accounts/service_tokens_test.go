package accounts

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// 给服务发令牌：明文只给一次、库里找不到；用了记下什么时候；作废以后下一次就用不了；同名的先作废才能再发；名字念不出来的不收；作废很久的清掉。
func TestServiceTokens(t *testing.T) {
	store, ctx := openTest(t), t.Context()
	admin, err := store.EnsureAdmin(ctx, testAdmin)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second)
	store.now = func() time.Time { return now }
	issued, secret, err := store.CreateServiceToken(ctx, admin.ID, " 监控 ", "zh")
	if err != nil || issued.Name != "监控" || !strings.HasPrefix(secret, ServiceTokenPrefix) || len(secret) < 50 {
		t.Fatalf("%+v %q %v", issued, secret, err)
	}
	var plain int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM service_tokens WHERE CAST(token_hash AS TEXT) LIKE '%' || ? || '%' OR id = ? OR name = ?`, secret, secret, secret).Scan(&plain); err != nil || plain != 0 {
		t.Errorf("库里有明文：%d %v", plain, err)
	}
	for _, bad := range []string{"", "x", secret[:len(secret)-1], secret + "a", strings.TrimPrefix(secret, ServiceTokenPrefix), issued.ID} {
		if _, err := store.AuthenticateService(ctx, bad); !errors.Is(err, ErrServiceNotAllowed) {
			t.Errorf("%q：%v", bad, err)
		}
	}
	if list, err := store.ServiceTokens(ctx); err != nil || len(list) != 1 || !list[0].LastUsedAt.IsZero() {
		t.Errorf("没用过：%+v %v", list, err)
	}
	now = now.Add(time.Hour)
	if used, err := store.AuthenticateService(ctx, secret); err != nil || used.ID != issued.ID || !used.LastUsedAt.Equal(now) {
		t.Errorf("%+v %v", used, err)
	}
	for _, name := range []string{"监控", "", "  ", "两\n行", strings.Repeat("长", MaxServiceNameRunes+1), "藏\u202e字"} {
		if _, _, err := store.CreateServiceToken(ctx, admin.ID, name, ""); err == nil {
			t.Errorf("%q 不该发得出来", name)
		}
	}
	if allowed, err := store.ServiceAllowed(ctx, "监控"); err != nil || !allowed {
		t.Error(allowed, err)
	}
	if err := store.RevokeServiceToken(ctx, issued.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AuthenticateService(ctx, secret); !errors.Is(err, ErrServiceNotAllowed) {
		t.Errorf("作废了的：%v", err)
	}
	if allowed, err := store.ServiceAllowed(ctx, "监控"); err != nil || allowed {
		t.Error(allowed, err)
	}
	if err := store.RevokeServiceToken(ctx, issued.ID); !errors.Is(err, ErrServiceNotFound) {
		t.Errorf("作废两次：%v", err)
	}
	again, newSecret, err := store.CreateServiceToken(ctx, admin.ID, "监控", "ja")
	if err != nil || newSecret == secret {
		t.Fatalf("作废以后再发：%v", err)
	}
	if list, err := store.ServiceTokens(ctx); err != nil || len(list) != 2 || list[0].ID != again.ID || list[1].RevokedAt.IsZero() {
		t.Errorf("能用的在前：%+v %v", list, err)
	}
	english, _, err := store.CreateServiceToken(ctx, admin.ID, "AtlHyper", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RevokeServiceToken(ctx, english.ID); err != nil {
		t.Fatal(err)
	}
	now = now.Add(revokedServiceKept + time.Hour)
	if err := store.PruneTokens(ctx); err != nil {
		t.Fatal(err)
	}
	if list, err := store.ServiceTokens(ctx); err != nil || len(list) != 1 || list[0].ID != again.ID {
		t.Errorf("作废很久的清掉，能用的留着：%+v %v", list, err)
	}
	// 只差大小写的是同一个来源：沿用以前的写法（它说过的那几件还记在那个名字下面），清单里看不到了也记得
	if renamed, _, err := store.CreateServiceToken(ctx, admin.ID, "atlhyper", ""); err != nil || renamed.Name != "AtlHyper" {
		t.Errorf("%+v %v", renamed, err)
	} else if err := store.RevokeServiceToken(ctx, renamed.ID); err != nil {
		t.Fatal(err)
	}
	now = now.Add(ServiceNameKept + time.Hour)
	if err := store.PruneTokens(ctx); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM service_tokens`).Scan(&left); err != nil || left != 1 {
		t.Errorf("最后都清掉：还剩 %d %v", left, err)
	}
	for i := range MaxServiceTokens - 1 {
		if _, _, err := store.CreateServiceToken(ctx, admin.ID, "服务"+strings.Repeat("一", i+1), ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := store.CreateServiceToken(ctx, admin.ID, "再来一个", ""); !errors.Is(err, ErrTooManyServices) {
		t.Errorf("太多：%v", err)
	}
}
