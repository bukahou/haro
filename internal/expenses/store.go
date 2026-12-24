package expenses

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/embedding"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/sqliteschema"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Store 把账目、小票、主人加的分类存在一个 SQLite 文件里。
type Store struct{ db *sql.DB }

// OpenStore 打开（没有就建）账目的库并升到最新。库里是主人的消费记录：目录 0700、文件 0600。path 为空 = 只在内存里。
func OpenStore(ctx context.Context, path string) (*Store, error) {
	db, err := sqliteschema.Open(ctx, path, migrationFiles, sqliteschema.Options{Private: true, Shared: []sqliteschema.Schema{changes.Schema}})
	if err != nil {
		return nil, fmt.Errorf("打开账目的库 %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

// Close 关掉库。
func (s *Store) Close() error { return s.db.Close() }

// --- 小票

// receiptColumns 是读小票的列：图片编号按顺序合成一个 JSON 数组。
const receiptColumns = `id, person, (SELECT json_group_array(attachment_id ORDER BY position) FROM receipt_images WHERE receipt_id = receipts.id),
	category_hint, note_hint, language, status, draft, failure, expense_id, revision, created_at, updated_at, photo_times, photo_digests,
	filed_by, merged, change_id, returned, matching`

// imageTable 是一种按顺序存图的表（小票的、账目的）：清掉一笔的图、按顺序放一张。
type imageTable struct{ clear, insert string }

var (
	receiptImages = imageTable{clear: `DELETE FROM receipt_images WHERE receipt_id = ?`,
		insert: `INSERT INTO receipt_images (receipt_id, position, attachment_id) VALUES (?, ?, ?)`}
	expenseImages = imageTable{clear: `DELETE FROM expense_images WHERE expense_id = ?`,
		insert: `INSERT INTO expense_images (expense_id, position, attachment_id) VALUES (?, ?, ?)`}
)

// imageIDs 是所有人的小票、账目记着的图片编号（删掉了、还没到期彻底删的账目，从账目里去掉、还没到期的图都算）。
func (s *Store) imageIDs(ctx context.Context) ([]string, error) {
	return sqliteschema.Strings(ctx, s.db, `SELECT attachment_id FROM receipt_images UNION SELECT attachment_id FROM expense_images
		UNION SELECT attachment_id FROM removed_images`)
}

func (s *Store) personImageIDs(ctx context.Context, person string) ([]string, error) {
	return sqliteschema.Strings(ctx, s.db, `SELECT i.attachment_id FROM receipt_images i JOIN receipts r ON r.id = i.receipt_id WHERE r.person = ?1
		UNION SELECT i.attachment_id FROM expense_images i JOIN expenses e ON e.id = i.expense_id WHERE e.person = ?1`, person)
}

// replace 把一笔的图整组换成 images（按顺序；空 = 都去掉）。
func (t imageTable) replace(ctx context.Context, db sqliteschema.Querier, id string, images []string) error {
	if _, err := db.ExecContext(ctx, t.clear, id); err != nil {
		return fmt.Errorf("清图片: %w", err)
	}
	for position, image := range images {
		if _, err := db.ExecContext(ctx, t.insert, id, position, image); err != nil {
			return fmt.Errorf("存图片: %w", err)
		}
	}
	return nil
}

// byImageJSON 是按原图编号记的一项存进库的样子（Receipt.PhotoTimes、PhotoDigests）。
func byImageJSON(values map[string]string) string {
	if len(values) == 0 {
		return "{}"
	}
	data, _ := json.Marshal(values) // 字符串的 map 编得成
	return string(data)
}

func (s *Store) insertReceipt(ctx context.Context, receipt Receipt) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `INSERT INTO receipts (id, person, category_hint, note_hint, language, status, draft, failure, expense_id,
		revision, created_at, updated_at, photo_times, photo_digests) VALUES (?, ?, ?, ?, ?, ?, NULL, '', NULL, 0, ?, ?, ?, ?)`, receipt.ID, receipt.Person,
		receipt.CategoryHint, receipt.NoteHint, receipt.Language, receipt.Status, receipt.CreatedAt.Unix(), receipt.UpdatedAt.Unix(),
		byImageJSON(receipt.PhotoTimes), byImageJSON(receipt.PhotoDigests)); err != nil {
		return fmt.Errorf("存小票: %w", err)
	}
	if err := receiptImages.replace(ctx, tx, receipt.ID, receipt.Images); err != nil {
		return err
	}
	return tx.Commit()
}

// changeReceiptImages 把一张还没入账的小票换成 receipt 写着的几张图（整组，按顺序）、分类和说明，重新等解析：草稿、失败原因清掉，
// revision 加一。已经入账的报 ErrState。返回新的 revision。
func (s *Store) changeReceiptImages(ctx context.Context, receipt Receipt, at time.Time) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var revision int64
	err = tx.QueryRowContext(ctx, `UPDATE receipts SET status = ?, draft = NULL, failure = '', matching = '{}', revision = revision + 1, updated_at = ?,
		photo_times = ?, photo_digests = ?, category_hint = ?, note_hint = ? WHERE id = ? AND status != ? RETURNING revision`, StatusParsing, at.Unix(),
		byImageJSON(receipt.PhotoTimes), byImageJSON(receipt.PhotoDigests), receipt.CategoryHint, receipt.NoteHint, receipt.ID, StatusConfirmed).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrState
	} else if err != nil {
		return 0, fmt.Errorf("改小票的图: %w", err)
	}
	if err := receiptImages.replace(ctx, tx, receipt.ID, receipt.Images); err != nil {
		return 0, err
	}
	return revision, tx.Commit()
}

// finishParse 存解析的结果（receipt 的 Status、Draft、Failure、Matching）：只改还在解析、图没再改过的（revision 对得上）；
// 解析期间改了图、整个删掉了的报 ErrState，什么都不改。
func finishParse(ctx context.Context, db sqliteschema.Querier, receipt Receipt) error {
	draft, err := draftJSON(receipt.Draft)
	if err != nil {
		return err
	}
	matching, err := json.Marshal(receipt.Matching)
	if err != nil {
		return err
	}
	return oneReceipt(db.ExecContext(ctx, `UPDATE receipts SET status = ?, draft = ?, failure = ?, matching = ?, updated_at = ?
		WHERE id = ? AND status = ? AND revision = ?`, receipt.Status, draft, receipt.Failure, string(matching), receipt.UpdatedAt.Unix(), receipt.ID,
		StatusParsing, receipt.Revision))
}

// oneReceipt 核对正好改到了那一张小票；没改到（已经不是要的那个状态了）时报 ErrState。
func oneReceipt(result sql.Result, err error) error {
	if err != nil {
		return fmt.Errorf("改小票: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil {
		return err
	} else if affected == 0 {
		return ErrState
	}
	return nil
}

// fileReceipt 入账：把小票标成已入账、记下是哪次改动，图从小票移到账目。receipt 的 Draft、FiledBy、Merged、ChangeID 是要记下的；
// expense 是新的一笔，或者合进去以后的那一笔（Images 已经连上小票的）。小票已经不是「解析好了」（另一个请求先确认了、
// 刚改了图又在解析：revision 对不上）时报 ErrState，调用方回滚事务、什么都不改。
func fileReceipt(ctx context.Context, tx *sql.Tx, receipt Receipt, expense Expense) error {
	data, err := draftJSON(receipt.Draft)
	if err != nil {
		return err
	}
	if err := oneReceipt(tx.ExecContext(ctx, `UPDATE receipts SET status = ?, draft = ?, expense_id = ?, filed_by = ?, merged = ?, change_id = ?, updated_at = ?
		WHERE id = ? AND status = ? AND revision = ?`, StatusConfirmed, data, expense.ID, receipt.FiledBy, receipt.Merged, receipt.ChangeID,
		expense.UpdatedAt.Unix(), receipt.ID, StatusReady, receipt.Revision)); err != nil {
		return err
	}
	if err := putExpense(ctx, tx, expense); err != nil {
		return err
	}
	if err := expenseImages.replace(ctx, tx, expense.ID, expense.Images); err != nil {
		return err
	}
	return receiptImages.replace(ctx, tx, receipt.ID, nil)
}

// returnReceipt 撤销入账：小票回到「解析好了」，images（它原来的图，按顺序）从账目 expenseID 那边还给它，等主人处理的天数重新算。
// 小票的记录没有了时（旧版的程序到期就清掉）用 fallback 重新建一张：图不能跟着没了。
func returnReceipt(ctx context.Context, tx *sql.Tx, fallback Receipt, expenseID string, images []string, at time.Time) error {
	err := oneReceipt(tx.ExecContext(ctx, `UPDATE receipts SET status = ?, expense_id = NULL, filed_by = '', merged = 0, change_id = '', returned = 1,
		created_at = ?, updated_at = ? WHERE id = ? AND status = ? AND expense_id = ?`, StatusReady, at.Unix(), at.Unix(), fallback.ID, StatusConfirmed, expenseID))
	if errors.Is(err, ErrState) {
		var draft any
		if draft, err = draftJSON(fallback.Draft); err != nil {
			return err
		}
		err = oneReceipt(tx.ExecContext(ctx, `INSERT INTO receipts (id, person, status, draft, returned, created_at, updated_at) VALUES (?, ?, ?, ?, 1, ?, ?)
			ON CONFLICT (id) DO NOTHING`, fallback.ID, fallback.Person, StatusReady, draft, at.Unix(), at.Unix()))
	}
	if errors.Is(err, ErrState) { // 小票在、却没记着入了这笔账：不会有，有就不动
		return changes.ErrChanged
	}
	if err != nil {
		return err
	}
	moved, err := json.Marshal(images)
	if err != nil {
		return err
	}
	for _, statement := range []string{`DELETE FROM expense_images WHERE attachment_id IN (SELECT value FROM json_each(?))`,
		`DELETE FROM removed_images WHERE attachment_id IN (SELECT value FROM json_each(?))`} {
		if _, err := tx.ExecContext(ctx, statement, string(moved)); err != nil {
			return fmt.Errorf("把图还给小票: %w", err)
		}
	}
	return receiptImages.replace(ctx, tx, fallback.ID, images)
}

// refileReceipt 找回撤销了的入账：小票再标成已入账（图已经由账目那边写回去了）。小票在这期间动过的（imagesAvailable 先核对过）报 ErrChanged。
func refileReceipt(ctx context.Context, tx *sql.Tx, receipt Receipt, at time.Time) error {
	err := oneReceipt(tx.ExecContext(ctx, `UPDATE receipts SET status = ?, expense_id = ?, filed_by = ?, merged = ?, change_id = ?, updated_at = ?
		WHERE id = ? AND (status = ? OR status = ? AND expense_id = ?)`, StatusConfirmed, receipt.ExpenseID, receipt.FiledBy, receipt.Merged, receipt.ChangeID,
		at.Unix(), receipt.ID, StatusReady, StatusConfirmed, receipt.ExpenseID)) // 旧版撤销时只删账目，小票还标着入的是这笔
	if errors.Is(err, ErrState) {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM receipts WHERE id = ?)`, receipt.ID).Scan(&exists); err != nil {
			return fmt.Errorf("查小票还在不在: %w", err)
		}
		if !exists { // 旧版撤销的，小票的记录满 30 天清掉了：图还在账目这边，只找回账目
			return nil
		}
		return changes.ErrChanged
	}
	if err != nil {
		return err
	}
	return receiptImages.replace(ctx, tx, receipt.ID, nil)
}

// receiptWithPhotos 是这个人交过的、图正好是这几张的小票（按内容认，不管顺序；几张都是时取最近交的）；没有时 ErrNotFound。
func (s *Store) receiptWithPhotos(ctx context.Context, person string, digests []string) (Receipt, error) {
	wanted := slices.Sorted(slices.Values(digests))
	found, err := s.receipts(ctx, `SELECT `+receiptColumns+` FROM receipts WHERE person = ? AND EXISTS
		(SELECT 1 FROM json_each(photo_digests) WHERE value = ?) ORDER BY created_at DESC, id`, person, wanted[0])
	if err != nil {
		return Receipt{}, err
	}
	for _, receipt := range found {
		if slices.Equal(slices.Sorted(maps.Values(receipt.PhotoDigests)), wanted) {
			return receipt, nil
		}
	}
	return Receipt{}, ErrNotFound
}

// span 是 [from, to) 一段时间。
type span struct{ from, to time.Time }

// sameAmount 是这个人合计正好是 total 的账目，早花的在前，最多 limit 笔：花在 near 里的，固定支出花在 fixed 里的（写明的日子和真的付款差几天），
// 照账单记的花在 billed 里的。
func (s *Store) sameAmount(ctx context.Context, person string, total money.Amount, near, fixed, billed span, limit int) ([]Expense, error) {
	return s.expenses(ctx, liveExpenses+` AND person = ? AND currency = ? AND total_micros = ? AND (spent_at >= ? AND spent_at < ? OR fixed_cost_id <> '' AND spent_at >= ? AND spent_at < ?
			OR spent_at >= ? AND spent_at < ? AND EXISTS (SELECT 1 FROM receipts WHERE receipts.id = expenses.receipt_id AND receipts.draft ->> '$.bill'))
		ORDER BY spent_at, created_at, id LIMIT ?`, person, total.Currency, total.Micros, near.from.Unix(), near.to.Unix(), fixed.from.Unix(), fixed.to.Unix(),
		billed.from.Unix(), billed.to.Unix(), limit)
}

// deleteReceipt 删一张还没确认的小票和它的图的记录（不是解析好 / 解析失败的报 ErrState）。
func (s *Store) deleteReceipt(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, `DELETE FROM receipts WHERE id = ? AND status IN (?, ?)`, id, StatusReady, StatusFailed)
	if err != nil {
		return fmt.Errorf("删小票: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil {
		return err
	} else if affected == 0 {
		return ErrState
	}
	if err := receiptImages.replace(ctx, tx, id, nil); err != nil {
		return err
	}
	return tx.Commit()
}

// pendingCount 是这个人在解析的小票有几张。
func (s *Store) pendingCount(ctx context.Context, person string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM receipts WHERE person = ? AND status = ?`, person, StatusParsing).Scan(&count)
	return count, err
}

// dropStaleReceipts 删掉 before 之前交的、不在解析的小票的记录，返回删了几条、它们还带着的图。入账了的，图早就跟着账目走了；记录也跟着账目留着
// （撤销入账要用），账目彻底删了才删。
// 哪些算、带着哪几张图都在同一个事务里看：这期间主人确认了的，要么先入了账、图已经不在小票上，要么小票已经没了、确认不成。
func (s *Store) dropStaleReceipts(ctx context.Context, before time.Time) (dropped int64, images []string, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	const stale = `created_at < ? AND status != ? AND (status != '` + StatusConfirmed + `' OR NOT EXISTS (SELECT 1 FROM expenses WHERE expenses.id = receipts.expense_id))`
	if images, err = sqliteschema.Strings(ctx, tx, `SELECT attachment_id FROM receipt_images WHERE receipt_id IN (SELECT id FROM receipts WHERE `+stale+`)`,
		before.Unix(), StatusParsing); err != nil {
		return 0, nil, fmt.Errorf("读过期小票的图: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM receipt_images WHERE receipt_id IN (SELECT id FROM receipts WHERE `+stale+`)`, before.Unix(), StatusParsing); err != nil {
		return 0, nil, fmt.Errorf("删过期小票的图: %w", err)
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM receipts WHERE `+stale, before.Unix(), StatusParsing)
	if err != nil {
		return 0, nil, fmt.Errorf("删过期的小票: %w", err)
	}
	if dropped, err = result.RowsAffected(); err != nil {
		return 0, nil, err
	}
	return dropped, images, tx.Commit()
}

func draftJSON(draft *Draft) (any, error) {
	if draft == nil {
		return nil, nil
	}
	data, err := json.Marshal(draft)
	if err != nil {
		return nil, err
	}
	return string(data), nil
}

func (s *Store) receipt(ctx context.Context, id string) (Receipt, error) {
	receipts, err := s.receipts(ctx, `SELECT `+receiptColumns+` FROM receipts WHERE id = ?`, id)
	if err != nil {
		return Receipt{}, err
	}
	if len(receipts) == 0 {
		return Receipt{}, ErrNotFound
	}
	return receipts[0], nil
}

// openReceipts 是这个人还没入账的小票（新的在前）。
func (s *Store) openReceipts(ctx context.Context, person string) ([]Receipt, error) {
	return s.receipts(ctx, `SELECT `+receiptColumns+` FROM receipts WHERE person = ? AND status != ? ORDER BY created_at DESC, id`, person, StatusConfirmed)
}

// awaitingReceipts 是解析好了等确认、没解析成的有几张。
func (s *Store) awaitingReceipts(ctx context.Context, person string) (count int, err error) {
	if err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM receipts WHERE person = ? AND status IN (?, ?)`, person, StatusReady, StatusFailed).Scan(&count); err != nil {
		return 0, fmt.Errorf("数等着处理的小票: %w", err)
	}
	return count, nil
}

// parsingReceipts 是还在解析的小票（服务端重启时没解析完的）。
func (s *Store) parsingReceipts(ctx context.Context) ([]Receipt, error) {
	return s.receipts(ctx, `SELECT `+receiptColumns+` FROM receipts WHERE status = ? ORDER BY created_at`, StatusParsing)
}

func (s *Store) receipts(ctx context.Context, query string, args ...any) ([]Receipt, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("读小票: %w", err)
	}
	defer rows.Close()
	var receipts []Receipt
	for rows.Next() {
		var receipt Receipt
		var images, photoTimes, photoDigests, matching string
		var draft, expense sql.NullString
		var created, updated int64
		if err := rows.Scan(&receipt.ID, &receipt.Person, &images, &receipt.CategoryHint, &receipt.NoteHint, &receipt.Language, &receipt.Status,
			&draft, &receipt.Failure, &expense, &receipt.Revision, &created, &updated, &photoTimes, &photoDigests, &receipt.FiledBy, &receipt.Merged,
			&receipt.ChangeID, &receipt.Returned, &matching); err != nil {
			return nil, fmt.Errorf("读小票: %w", err)
		}
		if err := json.Unmarshal([]byte(images), &receipt.Images); err != nil {
			return nil, fmt.Errorf("小票 %s 的图片编号解不开: %w", receipt.ID, err)
		}
		for _, stored := range []struct {
			name, text string
			into       any
		}{{"拍摄时间", photoTimes, &receipt.PhotoTimes}, {"图的摘要", photoDigests, &receipt.PhotoDigests}, {"和账目比的结果", matching, &receipt.Matching}} {
			if err := json.Unmarshal([]byte(stored.text), stored.into); err != nil {
				return nil, fmt.Errorf("小票 %s 的%s解不开: %w", receipt.ID, stored.name, err)
			}
		}
		if draft.Valid {
			receipt.Draft = &Draft{}
			if err := json.Unmarshal([]byte(draft.String), receipt.Draft); err != nil {
				return nil, fmt.Errorf("小票 %s 的草稿解不开: %w", receipt.ID, err)
			}
		}
		receipt.ExpenseID = expense.String
		receipt.CreatedAt, receipt.UpdatedAt = time.Unix(created, 0).UTC(), time.Unix(updated, 0).UTC()
		receipts = append(receipts, receipt)
	}
	return receipts, rows.Err()
}

// --- 账目

// expenseColumns 是存账目的列；读的时候另加图片编号（按顺序合成一个 JSON 数组，见 expenseSelect）。
const expenseColumns = `id, person, merchant, spent_at, currency, total_micros, subtotal_micros, tax_micros, items_include_tax, payment_method,
	category, note, items, receipt_id, from_outside, created_at, updated_at, fixed_cost_id, fixed_day, fixed_auto`

const expenseSelect = `SELECT ` + expenseColumns + `,
	(SELECT json_group_array(attachment_id ORDER BY position) FROM expense_images WHERE expense_id = expenses.id) FROM expenses`

// liveExpenses 只读在用的账目，后面接 AND 加条件：删掉的（还没到期彻底删）哪里都不算。
const liveExpenses = expenseSelect + ` WHERE deleted_at IS NULL`

// storedItem 是存进库的一行明细。
type storedItem struct {
	Name       string `json:"name"`
	PlainName  string `json:"plain_name,omitempty"`
	Quantity   string `json:"quantity,omitempty"`
	UnitPrice  *int64 `json:"unit_price_micros,omitempty"`
	Amount     int64  `json:"amount_micros"`
	TaxRate    string `json:"tax_rate,omitempty"`
	DiscountOf *int   `json:"discount_of,omitempty"`
}

// storedItems 是明细存进库的样子；itemsFrom 反过来（金额的币种是合计的币种）。
func storedItems(items []Item) []storedItem {
	stored := make([]storedItem, 0, len(items))
	for _, item := range items {
		row := storedItem{Name: item.Name, PlainName: item.PlainName, Quantity: item.Quantity, Amount: item.Amount.Micros, TaxRate: item.TaxRate,
			DiscountOf: item.DiscountOf}
		if item.UnitPrice.Currency != "" {
			unit := item.UnitPrice.Micros
			row.UnitPrice = &unit
		}
		stored = append(stored, row)
	}
	return stored
}

func itemsFrom(stored []storedItem, currency string) []Item {
	var items []Item
	for _, item := range stored {
		row := Item{Name: item.Name, PlainName: item.PlainName, Quantity: item.Quantity, Amount: money.Amount{Micros: item.Amount, Currency: currency},
			TaxRate: item.TaxRate, DiscountOf: item.DiscountOf}
		if item.UnitPrice != nil {
			row.UnitPrice = money.Amount{Micros: *item.UnitPrice, Currency: currency}
		}
		items = append(items, row)
	}
	return items
}

// putExpense 存一笔账（新的或整笔替换；图另外存），连同删掉旧向量，在调用方的事务里。
func putExpense(ctx context.Context, tx *sql.Tx, expense Expense) error {
	data, err := json.Marshal(storedItems(expense.Items))
	if err != nil {
		return err
	}
	var subtotal, tax, includeTax any
	if expense.ItemsIncludeTax != nil {
		includeTax = *expense.ItemsIncludeTax
	}
	if expense.Subtotal != nil {
		subtotal = expense.Subtotal.Micros
	}
	if expense.Tax != nil {
		tax = expense.Tax.Micros
	}
	// 改过的账先删掉向量（店名、明细、说明可能变了），后台按新的内容重算
	if err := dropVector(ctx, tx, expense.ID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO expenses (`+expenseColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET merchant = excluded.merchant, spent_at = excluded.spent_at, currency = excluded.currency,
			total_micros = excluded.total_micros, subtotal_micros = excluded.subtotal_micros, tax_micros = excluded.tax_micros,
			items_include_tax = excluded.items_include_tax, payment_method = excluded.payment_method, category = excluded.category,
			note = excluded.note, items = excluded.items, receipt_id = excluded.receipt_id, from_outside = excluded.from_outside,
			updated_at = excluded.updated_at`,
		expense.ID, expense.Person, expense.Merchant, expense.SpentAt.Unix(), expense.Total.Currency, expense.Total.Micros, subtotal, tax,
		includeTax, expense.PaymentMethod, expense.Category, expense.Note, string(data), expense.ReceiptID, expense.FromOutside,
		expense.CreatedAt.Unix(), expense.UpdatedAt.Unix(), expense.FixedCostID, expense.FixedDay, expense.FixedAuto) // 是哪条固定支出的只在新建时写，改账不动它
	if err != nil {
		return fmt.Errorf("存账目: %w", err)
	}
	return nil
}

func dropVector(ctx context.Context, tx *sql.Tx, id string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM expense_vectors WHERE expense_id = ?`, id); err != nil {
		return fmt.Errorf("删账目的向量: %w", err)
	}
	return nil
}

// expense 是一笔在用的账（删掉了的算没有）。
func (s *Store) expense(ctx context.Context, id string) (Expense, error) {
	return liveExpense(ctx, s.db, id)
}

func liveExpense(ctx context.Context, db sqliteschema.Querier, id string) (Expense, error) {
	expenses, err := queryExpenses(ctx, db, liveExpenses+` AND id = ?`, id)
	if err != nil {
		return Expense{}, err
	}
	if len(expenses) == 0 {
		return Expense{}, ErrNotFound
	}
	return expenses[0], nil
}

// Filter 是列账目的条件：[From, To) 的时间段，分类、店名（空 = 不限；店名是整个对上）。
type Filter struct {
	From, To time.Time
	Category string
	Merchant string
}

// matches 判断一笔账合不合条件（零值的条件不看）。
func (f Filter) matches(expense Expense) bool {
	return (f.From.IsZero() || !expense.SpentAt.Before(f.From)) && (f.To.IsZero() || expense.SpentAt.Before(f.To)) &&
		(f.Category == "" || expense.Category == f.Category) && (f.Merchant == "" || expense.Merchant == f.Merchant)
}

func (s *Store) list(ctx context.Context, person string, filter Filter) ([]Expense, error) {
	query := liveExpenses + ` AND person = ? AND spent_at >= ? AND spent_at < ?`
	args := []any{person, filter.From.Unix(), filter.To.Unix()}
	if filter.Category != "" {
		query += ` AND category = ?`
		args = append(args, filter.Category)
	}
	if filter.Merchant != "" {
		query += ` AND merchant = ?`
		args = append(args, filter.Merchant)
	}
	return s.expenses(ctx, query+` ORDER BY spent_at DESC, created_at DESC`, args...)
}

// search 是这个人店名、明细的名称（原文或通俗名）或说明里含有 text、合 filter 的账目（新的在前）；limit 为 0 时不限笔数。
func (s *Store) search(ctx context.Context, person, text string, filter Filter, limit int) ([]Expense, error) {
	pattern := sqliteschema.ContainsPattern(text)
	found, err := s.expenses(ctx, liveExpenses+` AND person = ? AND (merchant LIKE ? ESCAPE '\'
		OR note LIKE ? ESCAPE '\' OR EXISTS (SELECT 1 FROM json_each(items) WHERE json_extract(value, '$.name') LIKE ? ESCAPE '\'
			OR json_extract(value, '$.plain_name') LIKE ? ESCAPE '\'))
		ORDER BY spent_at DESC, created_at DESC`, person, pattern, pattern, pattern, pattern)
	if err != nil {
		return nil, err
	}
	found = slices.DeleteFunc(found, func(expense Expense) bool { return !filter.matches(expense) })
	if limit > 0 {
		found = found[:min(len(found), limit)]
	}
	return found, nil
}

// markExpenseDeleted 把一笔在用的账标成删掉了（图、来自的小票都留着，到期由 purgeDeleted 彻底删）；没有这笔账时 ErrNotFound。
func markExpenseDeleted(ctx context.Context, tx *sql.Tx, id string, at time.Time) error {
	result, err := tx.ExecContext(ctx, `UPDATE expenses SET deleted_at = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL`, at.Unix(), at.Unix(), id)
	if err != nil {
		return fmt.Errorf("删账目: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil {
		return err
	} else if affected == 0 {
		return ErrNotFound
	}
	return dropVector(ctx, tx, id)
}

// purgeDeleted 彻底删掉 before 或更早删掉的账目（恢复过的不在里面，又删了的按最近一次删的时间算）：连同来自的小票、改动记录里的内容，
// 返回删了几笔。它们的图转成「去掉的图」（去掉的时间 = 删账目的时间，也到期了），文件由 expiredImages 那一步删：
// 文件一次没删成，下次还记得要删。
func (s *Store) purgeDeleted(ctx context.Context, before time.Time) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	const due = `SELECT id FROM expenses WHERE deleted_at IS NOT NULL AND deleted_at <= ?`
	for _, statement := range []string{
		`INSERT INTO removed_images (attachment_id, expense_id, person, removed_at) SELECT i.attachment_id, e.id, e.person, e.deleted_at
			FROM expense_images i JOIN expenses e ON e.id = i.expense_id WHERE e.id IN (` + due + `)
			ON CONFLICT (attachment_id) DO NOTHING`,
		`DELETE FROM expense_images WHERE expense_id IN (` + due + `)`,
		`DELETE FROM expense_vectors WHERE expense_id IN (` + due + `)`,
		`DELETE FROM receipts WHERE expense_id IN (` + due + `)`,
	} {
		if _, err := tx.ExecContext(ctx, statement, before.Unix()); err != nil {
			return 0, fmt.Errorf("彻底删到期的账目: %w", err)
		}
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM expenses WHERE deleted_at IS NOT NULL AND deleted_at <= ?`, before.Unix())
	if err != nil {
		return 0, fmt.Errorf("彻底删到期的账目: %w", err)
	}
	purged, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM fixed_costs WHERE deleted_at IS NOT NULL AND deleted_at <= ?`, before.Unix()); err != nil {
		return 0, fmt.Errorf("彻底删到期的固定支出: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM fixed_cost_slots WHERE fixed_cost_id NOT IN (SELECT id FROM fixed_costs)`); err != nil {
		return 0, fmt.Errorf("清掉不在了的固定支出的哪几次: %w", err)
	}
	if err := errors.Join(changes.ClearGone(ctx, tx, expenseItem, "expenses"), changes.ClearGone(ctx, tx, fixedItem, "fixed_costs")); err != nil {
		return 0, err
	}
	return purged, tx.Commit()
}

// expiredImages 是 before 或更早从账目里去掉的图（现在又有账目、小票在用的不算）。
func (s *Store) expiredImages(ctx context.Context, before time.Time) ([]string, error) {
	return sqliteschema.Strings(ctx, s.db, `SELECT attachment_id FROM removed_images WHERE removed_at <= ?
		AND attachment_id NOT IN (SELECT attachment_id FROM expense_images) AND attachment_id NOT IN (SELECT attachment_id FROM receipt_images)`, before.Unix())
}

// forgetImage 去掉一张图的记录（文件已经删了）。
func (s *Store) forgetImage(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM removed_images WHERE attachment_id = ?`, id)
	return err
}

func (s *Store) expenses(ctx context.Context, query string, args ...any) ([]Expense, error) {
	return queryExpenses(ctx, s.db, query, args...)
}

func queryExpenses(ctx context.Context, db sqliteschema.Querier, query string, args ...any) ([]Expense, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("读账目: %w", err)
	}
	defer rows.Close()
	var expenses []Expense
	for rows.Next() {
		var expense Expense
		var spent, total, created, updated int64
		var currency, items string
		var subtotal, tax sql.NullInt64
		var includeTax sql.NullBool
		var images string
		if err := rows.Scan(&expense.ID, &expense.Person, &expense.Merchant, &spent, &currency, &total, &subtotal, &tax, &includeTax,
			&expense.PaymentMethod, &expense.Category, &expense.Note, &items, &expense.ReceiptID, &expense.FromOutside, &created, &updated,
			&expense.FixedCostID, &expense.FixedDay, &expense.FixedAuto, &images); err != nil {
			return nil, fmt.Errorf("读账目: %w", err)
		}
		expense.SpentAt, expense.CreatedAt, expense.UpdatedAt = time.Unix(spent, 0).UTC(), time.Unix(created, 0).UTC(), time.Unix(updated, 0).UTC()
		expense.Total = money.Amount{Micros: total, Currency: currency}
		if err := json.Unmarshal([]byte(images), &expense.Images); err != nil {
			return nil, fmt.Errorf("账目 %s 的图片编号解不开: %w", expense.ID, err)
		}
		if subtotal.Valid {
			expense.Subtotal = &money.Amount{Micros: subtotal.Int64, Currency: currency}
		}
		if tax.Valid {
			expense.Tax = &money.Amount{Micros: tax.Int64, Currency: currency}
		}
		if includeTax.Valid {
			expense.ItemsIncludeTax = &includeTax.Bool
		}
		var stored []storedItem
		if err := json.Unmarshal([]byte(items), &stored); err != nil {
			return nil, fmt.Errorf("账目 %s 的明细解不开: %w", expense.ID, err)
		}
		expense.Items = itemsFrom(stored, currency)
		expenses = append(expenses, expense)
	}
	return expenses, rows.Err()
}

// setExpenseImages 换掉一笔在用的账的图（整组，按顺序）；没有这笔账时报 ErrNotFound。
func setExpenseImages(ctx context.Context, tx *sql.Tx, id string, images []string, at time.Time) error {
	result, err := tx.ExecContext(ctx, `UPDATE expenses SET updated_at = ? WHERE id = ? AND deleted_at IS NULL`, at.Unix(), id)
	if err != nil {
		return fmt.Errorf("改账目的图: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil {
		return err
	} else if affected == 0 {
		return ErrNotFound
	}
	return moveImages(ctx, tx, id, images, at)
}

// moveImages 把一笔账的图换成 images：换下来的记成去掉了（文件先留着，到期再删），换回来的不再算去掉的。
func moveImages(ctx context.Context, tx *sql.Tx, id string, images []string, at time.Time) error {
	keep, err := json.Marshal(append([]string{}, images...))
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO removed_images (attachment_id, expense_id, person, removed_at)
		SELECT i.attachment_id, e.id, e.person, ? FROM expense_images i JOIN expenses e ON e.id = i.expense_id
		WHERE e.id = ? AND i.attachment_id NOT IN (SELECT value FROM json_each(?))
		ON CONFLICT (attachment_id) DO UPDATE SET removed_at = excluded.removed_at`, at.Unix(), id, string(keep)); err != nil {
		return fmt.Errorf("记下去掉的图: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM removed_images WHERE expense_id = ? AND attachment_id IN (SELECT value FROM json_each(?))`,
		id, string(keep)); err != nil {
		return fmt.Errorf("放回去掉的图: %w", err)
	}
	return expenseImages.replace(ctx, tx, id, images)
}

// imagesAvailable 核对 images 放得回这笔账：还在账上、是它去掉了还没到期的（removed 是最早什么时候去掉的，零值 = 都在），
// 或者撤销入账时还给了小票 receiptID、那张小票之后没动过。放不回时返回 changes.ErrExpired（到期删了）、ErrChanged（小票又动过）。
func imagesAvailable(ctx context.Context, tx *sql.Tx, id, receiptID string, images []string) (removed time.Time, err error) {
	var elsewhere []string
	for _, image := range images {
		var at sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT NULL FROM expense_images WHERE expense_id = ? AND attachment_id = ?
			UNION ALL SELECT removed_at FROM removed_images WHERE expense_id = ? AND attachment_id = ? LIMIT 1`, id, image, id, image).Scan(&at)
		if errors.Is(err, sql.ErrNoRows) {
			elsewhere = append(elsewhere, image)
			continue
		}
		if err != nil {
			return time.Time{}, fmt.Errorf("查图还在不在: %w", err)
		}
		if at.Valid && (removed.IsZero() || at.Int64 < removed.Unix()) {
			removed = time.Unix(at.Int64, 0).UTC()
		}
	}
	if len(elsewhere) == 0 {
		return removed, nil
	}
	var status string
	var filedAs sql.NullString
	switch err := tx.QueryRowContext(ctx, `SELECT status, expense_id FROM receipts WHERE id = ?`, receiptID).Scan(&status, &filedAs); {
	case errors.Is(err, sql.ErrNoRows), err == nil && filedAs.String == id: // 小票作废了；没退回过的，图是从账上去掉、到期删了
		return time.Time{}, changes.ErrExpired
	case err != nil:
		return time.Time{}, fmt.Errorf("查小票还在不在: %w", err)
	}
	held, err := sqliteschema.Strings(ctx, tx, `SELECT attachment_id FROM receipt_images WHERE receipt_id = ? ORDER BY position`, receiptID)
	if err != nil {
		return time.Time{}, fmt.Errorf("读小票的图: %w", err)
	}
	if status != StatusReady || !slices.Equal(held, elsewhere) {
		return time.Time{}, changes.ErrChanged
	}
	return removed, nil
}

// --- 按意思找用的向量

// expenseVector 是一笔账的向量和它属于谁。
type expenseVector struct {
	ID, Person string
	Vector     []float32
}

// unindexed 是还没有这个模型的向量的账目（早记的在前），最多 limit 笔。
func (s *Store) unindexed(ctx context.Context, model string, limit int) ([]Expense, error) {
	return s.expenses(ctx, liveExpenses+`
		AND NOT EXISTS (SELECT 1 FROM expense_vectors v WHERE v.expense_id = expenses.id AND v.model = ?)
		ORDER BY created_at, id LIMIT ?`, model, limit)
}

// saveVector 存一笔账的向量（再存就替换），交回存了没有：indexed 是算的时候的那笔账，现在内容已经不一样了（后台算的时候主人改了）、
// 或者删了的，不存。
func (s *Store) saveVector(ctx context.Context, indexed Expense, model string, vector []float32) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := liveExpense(ctx, tx, indexed.ID)
	if errors.Is(err, ErrNotFound) || (err == nil && meaningText(current) != meaningText(indexed)) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO expense_vectors (expense_id, model, vector) VALUES (?, ?, ?)
		ON CONFLICT (expense_id) DO UPDATE SET model = excluded.model, vector = excluded.vector`, indexed.ID, model, embedding.EncodeVector(vector)); err != nil {
		return false, fmt.Errorf("存账目的向量: %w", err)
	}
	return true, tx.Commit()
}

// vectors 是在用的账目里这个模型的全部向量。
func (s *Store) vectors(ctx context.Context, model string) ([]expenseVector, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT e.id, e.person, v.vector FROM expenses e JOIN expense_vectors v ON v.expense_id = e.id
		WHERE e.deleted_at IS NULL AND v.model = ?`, model)
	if err != nil {
		return nil, fmt.Errorf("读账目的向量: %w", err)
	}
	defer rows.Close()
	var vectors []expenseVector
	for rows.Next() {
		var item expenseVector
		var data []byte
		if err := rows.Scan(&item.ID, &item.Person, &data); err != nil {
			return nil, err
		}
		if item.Vector, err = embedding.DecodeVector(data); err != nil {
			return nil, fmt.Errorf("账目 %s 的向量解不开: %w", item.ID, err)
		}
		vectors = append(vectors, item)
	}
	return vectors, rows.Err()
}

// --- 分类

func (s *Store) customCategories(ctx context.Context, person string) ([]Category, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key, name FROM categories WHERE person = ? ORDER BY created_at`, person)
	if err != nil {
		return nil, fmt.Errorf("读分类: %w", err)
	}
	defer rows.Close()
	var categories []Category
	for rows.Next() {
		var category Category
		if err := rows.Scan(&category.Key, &category.Name); err != nil {
			return nil, err
		}
		categories = append(categories, category)
	}
	return categories, rows.Err()
}

func (s *Store) categoryUsed(ctx context.Context, person, key, except string) (bool, error) {
	var used bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM expenses WHERE person = ? AND category = ? AND id != ? AND deleted_at IS NULL)`,
		person, key, except).Scan(&used)
	if err != nil {
		return false, fmt.Errorf("查分类用过没有: %w", err)
	}
	return used, nil
}

func (s *Store) categoryOfMerchant(ctx context.Context, person, merchant string) (string, error) {
	var category string
	err := s.db.QueryRowContext(ctx, `SELECT category FROM expenses WHERE person = ? AND merchant = ? AND category != '' AND deleted_at IS NULL
		ORDER BY spent_at DESC, created_at DESC LIMIT 1`, person, merchant).Scan(&category)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("查这家店记在哪个分类: %w", err)
	}
	return category, nil
}

func (s *Store) addCategory(ctx context.Context, person, key, name string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO categories (person, key, name, created_at) VALUES (?, ?, ?, ?)`, person, key, name, at.Unix())
	if err != nil {
		return fmt.Errorf("加分类: %w", err)
	}
	return nil
}

func (s *Store) deleteCategory(ctx context.Context, person, key string) error {
	result, err := s.db.ExecContext(ctx, `DELETE FROM categories WHERE person = ? AND key = ?`, person, key)
	if err != nil {
		return err
	}
	if affected, err := result.RowsAffected(); err != nil || affected == 0 {
		return errors.Join(ErrNotFound, err)
	}
	return nil
}

// erasePerson 删掉这个人的全部账目（删掉了还没到期的也算）、小票、自己加的分类、改动记录。原图要先删（everyImageOf）。
func (s *Store) erasePerson(ctx context.Context, person string) error {
	return sqliteschema.ErasePerson(ctx, s.db, person, append([]string{
		`DELETE FROM receipt_images WHERE receipt_id IN (SELECT id FROM receipts WHERE person = ?)`, `DELETE FROM receipts WHERE person = ?`,
		`DELETE FROM expense_images WHERE expense_id IN (SELECT id FROM expenses WHERE person = ?)`, `DELETE FROM removed_images WHERE person = ?`,
		`DELETE FROM expense_vectors WHERE expense_id IN (SELECT id FROM expenses WHERE person = ?)`, `DELETE FROM expenses WHERE person = ?`,
		`DELETE FROM categories WHERE person = ?`, `DELETE FROM fixed_costs WHERE person = ?`, `DELETE FROM fixed_cost_slots WHERE person = ?`,
		`DELETE FROM fixed_cost_hints WHERE person = ?`,
		`DELETE FROM expense_settings WHERE person = ?`}, changes.EraseStatements...)...)
}

// everyImageOf 是这个人的全部原图（去掉了、文件还没删成的也算）。
func (s *Store) everyImageOf(ctx context.Context, person string) ([]string, error) {
	return sqliteschema.Strings(ctx, s.db, `SELECT i.attachment_id FROM receipt_images i JOIN receipts r ON r.id = i.receipt_id WHERE r.person = ?1
		UNION SELECT i.attachment_id FROM expense_images i JOIN expenses e ON e.id = i.expense_id WHERE e.person = ?1
		UNION SELECT attachment_id FROM removed_images WHERE person = ?1`, person)
}
