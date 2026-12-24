package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"
)

// 自己注销账号：马上退出全部设备、终端解绑（和改账号在同一个事务里），别的几件（停掉在跑的、作废外部服务的授权……）由 Closer 一件件做，
// 没做完的记在账号上，半路停了起来接着做。DeletionGrace 以内用原来的登录方式回来能撤销（ReopenAccount）；到期和管理员删的走同一处（Purger）。

// CloseAccount 把一个用着的账号改成正在注销：令牌全部作废、名下的终端全部删掉，steps 记成还没做完。管理员的账号报 ErrIsAdmin，不是用着的报 ErrAccountState。
func (s *Store) CloseAccount(ctx context.Context, id string, steps []string) (Account, error) {
	account, err := s.ByID(ctx, id)
	if err != nil {
		return Account{}, err
	}
	left, err := json.Marshal(append([]string{}, steps...))
	if err != nil {
		return Account{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Account{}, err
	}
	defer func() { _ = tx.Rollback() }()
	now := s.now()
	result, err := tx.ExecContext(ctx, `UPDATE accounts SET status = ?, disabled_at = ?, deletion_due_at = ?, closed_by_owner = 1, closing_steps = ?
		WHERE id = ? AND status = ? AND role != ?`, StatusDisabled, now.Unix(), now.Add(DeletionGrace).Unix(), string(left), id, StatusActive, RoleAdmin)
	if err != nil {
		return Account{}, fmt.Errorf("注销账号: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil {
		return Account{}, err
	} else if affected == 0 {
		if account.Role == RoleAdmin {
			return Account{}, ErrIsAdmin
		}
		return Account{}, ErrAccountState
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tokens SET revoked_at = ? WHERE account_id = ? AND revoked_at IS NULL`, now.Unix(), id); err != nil {
		return Account{}, fmt.Errorf("作废登录令牌: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM terminals WHERE account_id = ?`, id); err != nil {
		return Account{}, fmt.Errorf("解绑终端: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Account{}, err
	}
	return s.ByID(ctx, id)
}

// ReopenAccount 撤销自己注销的（还没到期的）：账号接着用。令牌、终端回不来，要重新登录、重新配对。
func (s *Store) ReopenAccount(ctx context.Context, id string) (Account, error) {
	return s.updateAccount(ctx, id, `status = ?, disabled_at = NULL, deletion_due_at = NULL, closed_by_owner = 0, closing_steps = '[]', erasure_failing_since = NULL,
		erasure_blocked_by = '[]'`, []any{StatusActive}, closedByOwner+` AND deletion_due_at > ?`, []any{s.now().Unix()})
}

// unfinishedClosings 是正在注销、还有几件没做完的账号。
func (s *Store) unfinishedClosings(ctx context.Context) ([]Account, error) {
	return s.accountsWhere(ctx, closedByOwner+` AND closing_steps != '[]'`)
}

// closingStepDone 记下这一件做完了；这期间撤销了注销的不记。
func (s *Store) closingStepDone(ctx context.Context, id, step string) error {
	account, err := s.ByID(ctx, id)
	if err != nil {
		return err
	}
	left, err := json.Marshal(slices.DeleteFunc(append([]string{}, account.ClosingSteps...), func(name string) bool { return name == step }))
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE accounts SET closing_steps = ? WHERE id = ? AND `+closedByOwner, string(left), id)
	return err
}

// ClosingStep 是注销时要做的一件：Run 做成返回 nil，能重来。
type ClosingStep struct {
	Name string
	Run  func(ctx context.Context, account Account) error
}

// Closer 替主人注销账号。
type Closer struct {
	Store  *Store
	Steps  []ClosingStep
	Logger *slog.Logger
	// Closed 在账号改成正在注销以后马上叫一次（断开它连着的终端），在那几件之前；nil = 不用
	Closed func(id string)
	// Every 是没做完的隔多久再试一次；0 = closingRetry
	Every time.Duration

	running sync.Mutex // 一次只做一个账号的：注销、撤销、接着做排开
}

// closingRetry：没做完的隔多久再试；closingWait：注销的那一下最多等这几件多久，等不及的后台接着做。定值
const (
	closingRetry = time.Hour
	closingWait  = 20 * time.Second
)

// Close 注销一个账号，把要做的几件做一遍；没做成的留着接着试。返回注销以后的账号（ClosingSteps 是还没做完的）。
func (c *Closer) Close(ctx context.Context, id string) (Account, error) {
	c.running.Lock()
	defer c.running.Unlock()
	names := make([]string, len(c.Steps))
	for i, step := range c.Steps {
		names[i] = step.Name
	}
	account, err := c.Store.CloseAccount(ctx, id, names)
	if err != nil {
		return Account{}, err
	}
	c.Logger.Info("他自己注销了账号", "account", id, "deletion_due", account.DeletionDueAt)
	if c.Closed != nil {
		c.Closed(id)
	}
	working, cancel := context.WithTimeout(context.WithoutCancel(ctx), closingWait) // 已经注销了：这几件不跟着请求断
	defer cancel()
	c.finish(working, account)
	return c.Store.ByID(context.WithoutCancel(ctx), id)
}

// Reopen 撤销注销。
func (c *Closer) Reopen(ctx context.Context, id string) (Account, error) {
	c.running.Lock()
	defer c.running.Unlock()
	account, err := c.Store.ReopenAccount(ctx, id)
	if err == nil {
		c.Logger.Info("他撤销了注销", "account", id)
	}
	return account, err
}

// Run 启动时、之后隔一阵把没做完的接着做，随 ctx 结束。
func (c *Closer) Run(ctx context.Context) {
	every := c.Every
	if every <= 0 {
		every = closingRetry
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		if err := c.resume(ctx); err != nil && ctx.Err() == nil {
			c.Logger.Error("读没注销完的账号出错（过一会儿再试）", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (c *Closer) resume(ctx context.Context) error {
	c.running.Lock()
	defer c.running.Unlock()
	unfinished, err := c.Store.unfinishedClosings(ctx)
	if err != nil {
		return err
	}
	for _, account := range unfinished {
		c.finish(ctx, account)
	}
	return nil
}

// finish 把 account 没做完的几件各做一遍：一件没成不耽误别的。
func (c *Closer) finish(ctx context.Context, account Account) {
	for _, step := range c.Steps {
		if !slices.Contains(account.ClosingSteps, step.Name) {
			continue
		}
		err := step.Run(ctx, account)
		if err == nil {
			err = c.Store.closingStepDone(ctx, account.ID, step.Name)
		}
		if err != nil && !errors.Is(err, context.Canceled) {
			c.Logger.Warn("注销账号：有一件没做成，过一会儿再试", "account", account.ID, "step", step.Name, "err", err)
		}
	}
}
