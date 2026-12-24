package connectors

import (
	"net/http"
	"slices"
	"testing"
)

// 注销账号时收回授权：马上不能再用、要重新接入；对方没作废成的照实说、之后接着请，作废成了就不再请；早就不认了的算作废了。别人接的不动。
func TestWithdraw(t *testing.T) {
	fake := newFakeService(t)
	service, ctx := openTestService(t, fake, nil), t.Context()
	connector := connectFake(t, service, fake)
	other, authorizeURL, err := service.Add(ctx, "account:b2", AddInput{AnyAddress: true, URL: fake.server.URL + "/mcp", Client: ClientWeb})
	if err != nil {
		t.Fatal(err)
	}
	if outcome := agree(t, service, fake, authorizeURL); outcome.Result != ResultConnected {
		t.Fatalf("别人的也接上：%+v", outcome)
	}
	fake.set(func() { fake.revokeStatus = http.StatusServiceUnavailable })
	left, err := service.Withdraw(ctx, caller)
	if err != nil || !slices.Equal(left, []string{"Test Mail"}) {
		t.Fatalf("对方没作废成：%v %v", left, err)
	}
	if status := statusOf(t, service, connector.ID); status != StatusExpired || len(service.SpecsFor(caller)) != 0 {
		t.Errorf("马上不能再用：%s", status)
	}
	if _, err := service.CallFor(verified(ctx), caller, searchCall); err == nil {
		t.Error("收回以后还调得动")
	}
	if token, err := service.token(ctx, connector.ID); err != nil || token != nil {
		t.Errorf("连接器上不留令牌：%v %v", token, err)
	}
	if token, err := service.token(ctx, other.ID); err != nil || token == nil {
		t.Errorf("别人的不动：%v %v", token, err)
	}
	if names, err := service.Unrevoked(ctx, "account:b2"); err != nil || len(names) != 0 {
		t.Errorf("别人的：%v %v", names, err)
	}
	fake.set(func() { fake.revokeStatus, fake.revoked = 0, nil })
	if err := service.RetryWithdrawn(ctx); err != nil {
		t.Fatal(err)
	}
	fake.set(func() {
		if !slices.Equal(fake.revoked, []string{"refresh-1"}) {
			t.Errorf("接着请对方作废：%v", fake.revoked)
		}
	})
	if names, err := service.Unrevoked(ctx, caller); err != nil || len(names) != 0 {
		t.Errorf("作废成了：%v %v", names, err)
	}
	if err := service.RetryWithdrawn(ctx); err != nil || len(fake.revoked) != 1 {
		t.Errorf("成了就不再请：%v %v", fake.revoked, err)
	}
	fake.set(func() { fake.revokeStatus, fake.revokeAnswer = http.StatusBadRequest, `{"error":"invalid_token"}` })
	if left, err := service.Withdraw(ctx, "account:b2"); err != nil || len(left) != 0 {
		t.Errorf("早就不认了的算作废了：%v %v", left, err)
	}
}

// 彻底删账号时，收回了还没作废的最后再请一次，存的都删掉。
func TestErasePersonDropsWithdrawnGrants(t *testing.T) {
	fake := newFakeService(t)
	service, ctx := openTestService(t, fake, nil), t.Context()
	connectFake(t, service, fake)
	fake.set(func() { fake.revokeStatus = http.StatusServiceUnavailable })
	if _, err := service.Withdraw(ctx, caller); err != nil {
		t.Fatal(err)
	}
	if err := service.ErasePerson(ctx, caller); err != nil {
		t.Fatal(err)
	}
	if grants, err := service.store.withdrawn(ctx, ""); err != nil || len(grants) != 0 || len(fake.revoked) != 2 {
		t.Errorf("%v %v，请了 %v", grants, err, fake.revoked)
	}
}
