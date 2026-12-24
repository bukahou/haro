package connectors

import (
	"net/http"
	"slices"
	"testing"
	"time"
)

// 注销账号时收回授权：马上不能再用、要重新接入；对方没作废成的照实说、之后接着请，作废成了就不再请；早就不认了的算作废了。别人接的不动。
func TestWithdraw(t *testing.T) {
	fake := newFakeService(t)
	service, ctx := openTestService(t, fake, nil), t.Context()
	now := time.Now()
	service.now = func() time.Time { return now }
	connector := connectFake(t, service, fake)
	other, authorizeURL, err := service.Add(ctx, "account:b2", AddInput{AnyAddress: true, URL: fake.server.URL + "/mcp", Client: ClientWeb})
	if err != nil {
		t.Fatal(err)
	}
	if outcome := agree(t, service, fake, authorizeURL); outcome.Result != ResultConnected {
		t.Fatalf("别人的也接上：%+v", outcome)
	}
	fake.set(func() { fake.revokeStatus = http.StatusServiceUnavailable })
	now = now.Add(time.Minute)
	left, err := service.Withdraw(ctx, caller)
	if err != nil || !slices.Equal(left, []string{"Test Mail"}) {
		t.Fatalf("对方没作废成：%v %v", left, err)
	}
	if status := statusOf(t, service, connector.ID); status != StatusExpired {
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

// googleLike 是照谷歌那样收回授权的服务：作废一份，给过这个应用的全都没了（developers.google.com/identity/protocols/oauth2/web-server「Token revocation」）。
func googleLike(t *testing.T) (*fakeService, *Service) {
	fake := newFakeService(t)
	fake.revokesAll = true
	return fake, openTestService(t, fake, nil)
}

func (f *fakeService) down(down bool) {
	f.set(func() {
		if f.revokeStatus = 0; down {
			f.revokeStatus = http.StatusServiceUnavailable
		}
	})
}

func (f *fakeService) revocations() (tokens []string) {
	f.set(func() { tokens = slices.Clone(f.revoked) })
	return tokens
}

func mustWork(t *testing.T, service *Service, person string) {
	t.Helper()
	if _, err := service.CallFor(verified(t.Context()), person, searchCall); err != nil {
		t.Errorf("新接上的要能用：%v", err)
	}
}

func retry(t *testing.T, service *Service) {
	t.Helper()
	if err := service.RetryWithdrawn(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func pending(t *testing.T, service *Service, person string) int {
	t.Helper()
	grants, err := service.store.withdrawn(t.Context(), person)
	if err != nil {
		t.Fatal(err)
	}
	return len(grants)
}

func withdrawn(t *testing.T, service *Service, person string) {
	t.Helper()
	if _, err := service.Withdraw(t.Context(), person); err != nil {
		t.Fatal(err)
	}
}

func reconnect(t *testing.T, service *Service, fake *fakeService, person, id string) {
	t.Helper()
	authorizeURL, err := service.Authorize(t.Context(), person, id, ClientWeb)
	if err != nil {
		t.Fatal(err)
	}
	if outcome := agree(t, service, fake, authorizeURL); outcome.Result != ResultConnected {
		t.Fatalf("重新接上：%+v", outcome)
	}
}

// 收回的授权还没作废成，同一个服务又接上了：再请对方作废会把新接的一起收回，所以等新的不用了再请 —— 不管是撤销注销以后重新接入、删掉再加，还是别的账号来接。
func TestReconnectedServiceOutlivesTheOldGrant(t *testing.T) {
	t.Run("重新接入", func(t *testing.T) {
		fake, service := googleLike(t)
		connector := connectFake(t, service, fake)
		fake.down(true)
		withdrawn(t, service, caller)
		reconnect(t, service, fake, caller, connector.ID)
		fake.down(false)
		before := len(fake.revocations())
		retry(t, service)
		if got := fake.revocations(); len(got) != before {
			t.Errorf("新的还在用，不能请：%v", got)
		}
		mustWork(t, service, caller)
		// 不用了：两份都要作废
		if err := service.Remove(t.Context(), caller, connector.ID); err != nil {
			t.Fatal(err)
		}
		retry(t, service)
		if got := fake.revocations()[before:]; !slices.Equal(got, []string{"refresh-of-2", "refresh-of-1"}) || pending(t, service, caller) != 0 {
			t.Errorf("断开以后，旧的那份也要作废：%v，还剩 %d", got, pending(t, service, caller))
		}
	})
	t.Run("删掉再加", func(t *testing.T) {
		fake, service := googleLike(t)
		connector := connectFake(t, service, fake)
		fake.down(true)
		withdrawn(t, service, caller)
		if err := service.Remove(t.Context(), caller, connector.ID); err != nil {
			t.Fatal(err)
		}
		connectFake(t, service, fake)
		fake.down(false)
		retry(t, service)
		mustWork(t, service, caller)
	})
	t.Run("别的账号来接", func(t *testing.T) {
		fake, service := googleLike(t)
		connectFake(t, service, fake)
		fake.down(true)
		withdrawn(t, service, caller)
		connectAs(t, service, fake, "account:b2")
		fake.down(false)
		retry(t, service)
		mustWork(t, service, "account:b2")
		if err := service.ErasePerson(t.Context(), caller); err != nil { // 彻底删的时候也一样；记录照删
			t.Fatal(err)
		}
		mustWork(t, service, "account:b2")
		if pending(t, service, caller) != 0 {
			t.Error("彻底删了，令牌不留")
		}
	})
}

// 真的不再用的照样要作废：接上之前先请一次；别的账号本来就接着的，不挡。
func TestOldGrantIsStillRevoked(t *testing.T) {
	t.Run("重新接入之前", func(t *testing.T) {
		fake, service := googleLike(t)
		connector := connectFake(t, service, fake)
		fake.down(true)
		withdrawn(t, service, caller)
		fake.down(false)
		authorizeURL, err := service.Authorize(t.Context(), caller, connector.ID, ClientWeb)
		if err != nil {
			t.Fatal(err)
		}
		if got := fake.revocations(); len(got) != 2 || pending(t, service, caller) != 0 {
			t.Errorf("主人去同意之前，旧的已经作废：%v", got)
		}
		if outcome := agree(t, service, fake, authorizeURL); outcome.Result != ResultConnected {
			t.Fatalf("%+v", outcome)
		}
		retry(t, service)
		mustWork(t, service, caller)
	})
	t.Run("别的账号本来就接着", func(t *testing.T) {
		fake := newFakeService(t)
		service := openTestService(t, fake, nil)
		now := time.Now()
		service.now = func() time.Time { return now }
		connectFake(t, service, fake)
		connectAs(t, service, fake, "account:b2")
		now = now.Add(time.Millisecond) // 同一秒里也分得清先后
		fake.down(true)
		withdrawn(t, service, caller)
		fake.down(false)
		retry(t, service)
		if pending(t, service, caller) != 0 {
			t.Error("别人早就接着的，不挡这一份")
		}
	})
	t.Run("又注销一次", func(t *testing.T) { // 两次接的可能是两个谷歌账号：一份都不能丢
		fake, service := googleLike(t)
		connector := connectFake(t, service, fake)
		fake.down(true)
		withdrawn(t, service, caller)
		reconnect(t, service, fake, caller, connector.ID)
		withdrawn(t, service, caller)
		if pending(t, service, caller) != 2 {
			t.Errorf("两份都等着作废，现在 %d", pending(t, service, caller))
		}
		if list, err := service.Unrevoked(t.Context(), caller); err != nil || len(list) != 1 {
			t.Errorf("同一个服务只写一次：%v %v", list, err)
		}
		fake.down(false)
		before := len(fake.revocations())
		retry(t, service)
		if got := fake.revocations()[before:]; len(got) != 2 || pending(t, service, caller) != 0 {
			t.Errorf("两份都作废：%v", got)
		}
	})
	t.Run("彻底删", func(t *testing.T) {
		fake, service := googleLike(t)
		connector := connectFake(t, service, fake)
		fake.down(true)
		withdrawn(t, service, caller)
		reconnect(t, service, fake, caller, connector.ID)
		fake.down(false)
		before := len(fake.revocations())
		if err := service.ErasePerson(t.Context(), caller); err != nil {
			t.Fatal(err)
		}
		got := fake.revocations()[before:]
		slices.Sort(got)
		if !slices.Equal(got, []string{"refresh-of-1", "refresh-of-2"}) {
			t.Errorf("两份都要请：%v", got)
		}
	})
}

// 正在接的半路（主人在对方那里同意、haro 在换令牌）也不能请：同意已经给了，作废会把它一起收回。没同意完、过了期限的不挡。
func TestNoRevocationWhileConnecting(t *testing.T) {
	fake, service := googleLike(t)
	now := time.Now()
	service.now = func() time.Time { return now }
	connector := connectFake(t, service, fake)
	fake.down(true)
	withdrawn(t, service, caller)
	authorizeURL, err := service.Authorize(t.Context(), caller, connector.ID, ClientWeb)
	if err != nil {
		t.Fatal(err)
	}
	fake.down(false)
	before := len(fake.revocations())
	retry(t, service)
	if got := fake.revocations(); len(got) != before {
		t.Fatalf("主人正在对方那里同意：%v", got)
	}
	retried := make(chan struct{})
	fake.set(func() {
		fake.onExchange = func() {
			go func() { defer close(retried); _ = service.RetryWithdrawn(t.Context()) }()
			time.Sleep(50 * time.Millisecond) // 让它跑到请对方作废那一步（有错的话）
		}
	})
	if outcome := agree(t, service, fake, authorizeURL); outcome.Result != ResultConnected {
		t.Fatalf("%+v", outcome)
	}
	<-retried
	mustWork(t, service, caller)
	if got := fake.revocations(); len(got) != before {
		t.Errorf("换令牌的半路请了：%v", got)
	}

	// 去了没同意：过了期限就照样作废
	fake.set(func() { fake.onExchange = nil })
	fake.down(true)
	withdrawn(t, service, caller)
	if _, err := service.Authorize(t.Context(), caller, connector.ID, ClientWeb); err != nil {
		t.Fatal(err)
	}
	fake.down(false)
	now = now.Add(flowLifetime - time.Second)
	if retry(t, service); pending(t, service, caller) == 0 {
		t.Error("还没到期限，主人可能正在同意")
	}
	now = now.Add(2 * time.Second)
	if retry(t, service); pending(t, service, caller) != 0 {
		t.Error("没同意完、过了期限的不挡")
	}
}

// 请对方作废收回的授权要用拿到它时的那个客户端：换了新登记的，旧的也要留着。
func TestWithdrawnGrantKeepsItsClient(t *testing.T) {
	fake := newFakeService(t)
	service, ctx := openTestService(t, fake, nil), t.Context()
	connector := connectFake(t, service, fake)
	fake.down(true)
	withdrawn(t, service, caller)
	if err := service.Remove(ctx, caller, connector.ID); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"client-2", "client-3"} {
		if err := service.store.saveOAuthClient(ctx, fake.server.URL, testCallback, storedClient{ClientID: id}, time.Now().Add(time.Duration(i+1)*2*replacedClientKept)); err != nil {
			t.Fatal(err)
		}
	}
	fake.down(false)
	retry(t, service)
	if pending(t, service, caller) != 0 {
		t.Error("旧的客户端没了，再也作废不了")
	}
}
