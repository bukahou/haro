package changes

import (
	"context"
	"crypto/rand"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/bukahou/haro/internal/sqliteschema"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Schema 是改动记录的表结构：要记改动的库打开时带上它（sqliteschema.Options.Shared）。记事和日历在同一个文件里，用的是同一份表。
var Schema = sqliteschema.Schema{Files: migrationFiles, VersionTable: "goose_db_version_changes"}

// EraseStatements 是彻底删一个人的数据时，要在每个有改动记录的库里跟着做的（交给 sqliteschema.ErasePerson，参数都是这个人）：
// 属于他的整条删掉；全家共用的留着，做的人清空。
var EraseStatements = []string{
	`DELETE FROM change_items WHERE change_id IN (SELECT id FROM changes WHERE person = ?)`,
	`DELETE FROM changes WHERE person = ?`,
	`UPDATE changes SET actor = '' WHERE actor = ?`,
}

// ClearGone 把已经彻底没有了的东西，在提到它的每一条改动里的内容都清掉（记的、改的、删的）；改动本身（什么时候、做了什么）留着。
// table 是存这种东西的表（编号列叫 id）：行没了就算彻底没有了，旧版程序删的也算。彻底删的那个事务里、删完行再调用。
func ClearGone(ctx context.Context, tx *sql.Tx, itemType, table string) error {
	gone := `item_type = ? AND cleared = 0 AND item_id NOT IN (SELECT CAST(id AS TEXT) FROM ` + table + `)`
	for _, statement := range []string{
		`UPDATE changes SET extra = '' WHERE id IN (SELECT change_id FROM change_items WHERE ` + gone + `)`,
		`UPDATE change_items SET before_state = NULL, after_state = NULL, cleared = 1 WHERE ` + gone,
	} {
		if _, err := tx.ExecContext(ctx, statement, itemType); err != nil {
			return fmt.Errorf("清掉改动记录里的内容: %w", err)
		}
	}
	return nil
}

// issued 是这个进程发过几个编号：同一毫秒里的几条按它分先后。
var issued atomic.Uint32

// newID 是一个改动的编号：时间（毫秒，12 位十六进制）+ 序号（4 位）+ 随机 16 位。按编号排就是按时间排，几个库的合在一起也行。
func newID(at time.Time) (string, error) {
	random := make([]byte, 8)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	return fmt.Sprintf("%012x%04x%s", max(at.UnixMilli(), 0), uint16(issued.Add(1)), hex.EncodeToString(random)), nil
}

func insert(ctx context.Context, tx *sql.Tx, change Change) error {
	var occurrence any
	if !change.Occurrence.IsZero() {
		occurrence = change.Occurrence.Unix()
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO changes (id, person, actor, kind, action, scope, occurrence_at, at_ms, undoes, extra)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, change.ID, change.Person, change.Actor, change.Kind, change.Action, change.Scope, occurrence,
		change.At.UnixMilli(), change.Undoes, string(change.Extra)); err != nil {
		return fmt.Errorf("记改动: %w", err)
	}
	for position, item := range change.Items {
		if _, err := tx.ExecContext(ctx, `INSERT INTO change_items (change_id, position, item_type, item_id, before_state, after_state)
			VALUES (?, ?, ?, ?, ?, ?)`, change.ID, position, item.Type, item.ID, nullable(item.Before), nullable(item.After)); err != nil {
			return fmt.Errorf("记改动动到的: %w", err)
		}
	}
	return nil
}

func nullable(state json.RawMessage) any {
	if state == nil {
		return nil
	}
	return string(state)
}

const selectChanges = `SELECT id, person, actor, kind, action, scope, occurrence_at, at_ms, undoes, extra FROM changes WHERE `

// visible 是「这几个人名下的、这几类的」条件和它的参数。
func visible(owners []string, kinds []Kind) (string, []any) {
	args := make([]any, 0, len(owners)+len(kinds))
	for _, owner := range owners {
		args = append(args, owner)
	}
	for _, kind := range kinds {
		args = append(args, kind)
	}
	return `person IN (` + marks(len(owners)) + `) AND kind IN (` + marks(len(kinds)) + `)`, args
}

// marks 是 n 个参数的占位；没有参数时谁都对不上（IN (NULL)）。
func marks(n int) string {
	if n == 0 {
		return `NULL`
	}
	return strings.Repeat("?, ", n-1) + "?"
}

func selectOne(ctx context.Context, tx *sql.Tx, owners []string, kinds []Kind, id string) ([]Change, error) {
	condition, args := visible(owners, kinds)
	return selectWith(ctx, tx, condition+` AND id = ?`, append(args, id)...)
}

func selectList(ctx context.Context, tx *sql.Tx, owners []string, kinds []Kind, query Query) ([]Change, error) {
	condition, args := visible(owners, kinds)
	if len(query.Actions) > 0 {
		condition += ` AND action IN (` + marks(len(query.Actions)) + `)`
		for _, action := range query.Actions {
			args = append(args, action)
		}
	}
	if query.SkipUndos {
		condition += ` AND undoes = ''`
	}
	if query.Before != "" {
		condition += ` AND id < ?`
		args = append(args, query.Before)
	}
	return selectWith(ctx, tx, condition+` ORDER BY id DESC LIMIT ?`, append(args, max(query.Limit, 0))...)
}

func selectWith(ctx context.Context, tx *sql.Tx, condition string, args ...any) ([]Change, error) {
	rows, err := tx.QueryContext(ctx, selectChanges+condition, args...)
	if err != nil {
		return nil, fmt.Errorf("读改动记录: %w", err)
	}
	defer rows.Close()
	var list []Change
	for rows.Next() {
		var change Change
		var occurrence sql.NullInt64
		var at int64
		var extra string
		if err := rows.Scan(&change.ID, &change.Person, &change.Actor, &change.Kind, &change.Action, &change.Scope, &occurrence, &at,
			&change.Undoes, &extra); err != nil {
			return nil, fmt.Errorf("读改动记录: %w", err)
		}
		change.At = time.UnixMilli(at).UTC()
		if occurrence.Valid {
			change.Occurrence = time.Unix(occurrence.Int64, 0).UTC()
		}
		if extra != "" {
			change.Extra = json.RawMessage(extra)
		}
		list = append(list, change)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读改动记录: %w", err)
	}
	for i := range list {
		if list[i].Items, err = selectItems(ctx, tx, list[i].ID); err != nil {
			return nil, err
		}
	}
	return list, nil
}

func selectItems(ctx context.Context, tx *sql.Tx, changeID string) ([]Item, error) {
	rows, err := tx.QueryContext(ctx, `SELECT item_type, item_id, before_state, after_state, cleared FROM change_items
		WHERE change_id = ? ORDER BY position`, changeID)
	if err != nil {
		return nil, fmt.Errorf("读改动动到的: %w", err)
	}
	defer rows.Close()
	var items []Item
	for rows.Next() {
		var item Item
		var before, after sql.NullString
		if err := rows.Scan(&item.Type, &item.ID, &before, &after, &item.Cleared); err != nil {
			return nil, fmt.Errorf("读改动动到的: %w", err)
		}
		if before.Valid {
			item.Before = json.RawMessage(before.String)
		}
		if after.Valid {
			item.After = json.RawMessage(after.String)
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// CreatedState 是一样东西刚建出来时的样子（记录里最早的那次新建）：看它后来动没动过，比更新时间准（撤销了又找回来的，时间变了、内容没变）。
// 没记过、内容清掉了的返回 nil。db 是存它的那个库（或者它的事务）。
func CreatedState(ctx context.Context, db sqliteschema.Querier, itemType, id string) (json.RawMessage, error) {
	var state sql.NullString
	err := db.QueryRowContext(ctx, `SELECT i.after_state FROM change_items i JOIN changes c ON c.id = i.change_id
		WHERE i.item_type = ? AND i.item_id = ? AND i.before_state IS NULL ORDER BY c.seq LIMIT 1`, itemType, id).Scan(&state)
	switch {
	case errors.Is(err, sql.ErrNoRows), err == nil && !state.Valid:
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("读建的时候的样子: %w", err)
	}
	return json.RawMessage(state.String), nil
}

// EarlierStates 是一样东西每次改动之前的样子，新的在前；还没有它、内容清掉了的不在里面，撤销、找回之前的也不在（那是主人不要了的样子）。db 同 CreatedState。
func EarlierStates(ctx context.Context, db sqliteschema.Querier, itemType, id string) ([]json.RawMessage, error) {
	states, err := sqliteschema.Strings(ctx, db, `SELECT i.before_state FROM change_items i JOIN changes c ON c.id = i.change_id
		WHERE i.item_type = ? AND i.item_id = ? AND i.before_state IS NOT NULL AND c.undoes = '' ORDER BY c.seq DESC`, itemType, id)
	if err != nil {
		return nil, fmt.Errorf("读以前的样子: %w", err)
	}
	earlier := make([]json.RawMessage, 0, len(states))
	for _, state := range states {
		earlier = append(earlier, json.RawMessage(state))
	}
	return earlier, nil
}

// lastWasUndoOf 判断最近动到这一条的那次改动是不是在撤销 id 那一次（撤销以后又找回、再撤销……的，顺着往回找）。
func lastWasUndoOf(ctx context.Context, tx *sql.Tx, item Item, id string) (bool, error) {
	var undoes string
	err := tx.QueryRowContext(ctx, `SELECT c.undoes FROM change_items i JOIN changes c ON c.id = i.change_id
		WHERE i.item_type = ? AND i.item_id = ? ORDER BY c.seq DESC LIMIT 1`, item.Type, item.ID).Scan(&undoes)
	for err == nil && undoes != "" {
		if undoes == id {
			return true, nil
		}
		err = tx.QueryRowContext(ctx, `SELECT undoes FROM changes WHERE id = ?`, undoes).Scan(&undoes)
	}
	if err == nil || errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return false, fmt.Errorf("读最近一次改动: %w", err)
}
