// Package research 是后台调查（v5 第 3 节）：主对话派任务、立刻回话；调查在服务端进程的后台跑，
// 受程序强制的上限约束（时间 / 轮数 / 搜索次数 / token，R2），结论写进任务账本；
// 每轮对话的系统提示词里放「任务板」（R3 a / R4），服务端不会忘了自己派过什么、查到了什么。
//
// 对外：OpenTaskStore（Facade）+ TaskStore（接口）；Runner（排队与执行，兼任 brain.Briefer；主对话的三个工具由 internal/tools
// 的 ResearchTools 按它注册）。要用的联网搜索、额度与记账是这里定义的小接口（ports.go），由装配处接上。
package research

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/sqliteschema"
	"github.com/bukahou/haro/internal/webaddress"
)

// Status 是任务状态。
type Status string

const (
	StatusQueued      Status = "queued"      // 排队中
	StatusRunning     Status = "running"     // 在查
	StatusDone        Status = "done"        // 查完了
	StatusPartial     Status = "partial"     // 结论可能不全：到上限收工，或审查发现的疑点没能复查
	StatusFailed      Status = "failed"      // 出错（模型 / 搜索服务不可用）
	StatusCancelled   Status = "cancelled"   // 主人说不查了
	StatusInterrupted Status = "interrupted" // 服务端重启，没接着查
)

// Label 是给模型看的中文状态。
func (s Status) Label() string {
	switch s {
	case StatusQueued:
		return "排队中"
	case StatusRunning:
		return "正在查"
	case StatusDone:
		return "查完了"
	case StatusPartial:
		return "查了一部分（可能不全）"
	case StatusFailed:
		return "失败了"
	case StatusCancelled:
		return "取消了"
	case StatusInterrupted:
		return "被中断了（服务端重启）"
	default:
		return string(s)
	}
}

// Finished 判断任务是不是已经结束。
func (s Status) Finished() bool { return s != StatusQueued && s != StatusRunning }

// Task 是一个调查任务。
type Task struct {
	ID         int64     `json:"id"`
	Person     string    `json:"-"`
	Question   string    `json:"question"`
	Status     Status    `json:"-"`
	StatusText string    `json:"status"`
	Conclusion string    `json:"conclusion,omitempty"`
	Sources    []string  `json:"sources,omitempty"`
	StopReason string    `json:"stop_reason,omitempty"` // 为什么没查完 / 为什么失败；查完了但没审查成时也写在这里
	CreatedAt  time.Time `json:"created_at"`
	FinishedAt time.Time `json:"-"`
	Reported   bool      `json:"-"` // 结论（或失败）已经告诉过主人

	// Conditions 是主人查到一半补的条件（按补的先后）：和 Question 合起来才是要查的
	Conditions []string `json:"conditions,omitempty"`
	// PreviousID 是再查一次时上一次的那个（0 = 不是再查的），NextID 是后来再查它的最新一个（0 = 没有）；Compared 是和上一次比（nil = 没比）
	PreviousID int64       `json:"previous_id,omitempty"`
	NextID     int64       `json:"-"`
	Compared   *Comparison `json:"compared_with_previous,omitempty"`
	// RecheckNote 是后来重新查过、正在重新查时给模型看的一句（Runner.Status 填）
	RecheckNote string `json:"recheck_note,omitempty"`
	// SourceTitles 是 Sources 各自的标题（一一对应；没有标题的、开始记之前的为空）
	SourceTitles []string `json:"-"`
	// Progress 是在查的查到哪一步（Runner 填；结束了的是 nil），ProgressText 是它写成的一句，交给对话里的模型
	Progress     *Progress `json:"-"`
	ProgressText string    `json:"progress,omitempty"`
	// ConditionBlock：现在为什么不能补条件；空 = 能（Runner 填）
	ConditionBlock ConditionBlock `json:"-"`

	// Depth 是查得多细；DepthText 是给模型看的（普通的不写）
	Depth     Depth  `json:"-"`
	DepthText string `json:"depth,omitempty"`
	// Private：内容不写进日志（派它的那一轮标了 brain.WithPrivateLog）
	Private bool `json:"-"`

	// TellAloud：主人说了查完马上说出来；Language 是派它那句话的语言；FromOutside：问题是模型看得到别人写的内容时写下的
	TellAloud   bool   `json:"-"`
	Language    string `json:"-"`
	FromOutside bool   `json:"-"`
}

// NewTask 是要建的一个调查任务。
type NewTask struct {
	Person, Question string
	Depth            Depth // 空 = 普通
	// PreviousID：再查一次的是哪一个（0 = 新的问题）；这时问题、补过的条件都照上一次的，不看 Question、Conditions
	PreviousID int64
	Conditions []string
	TellAloud  bool // 见 Task.TellAloud
	// 下面几项由 Runner.Start 照派它的那一轮填
	Private, FromOutside bool
	Language             string
}

// Note 是调查时拿到的一份资料：搜索结果给的网址、标题、摘要，和读到的正文（没读的为空）。
type Note struct {
	URL, Title, Snippet, Content string
}

// FullQuestion 是带上补的条件的问题。
func (t Task) FullQuestion() string { return questionWith(t.Question, t.Conditions) }

// TaskStore 是任务账本。
type TaskStore interface {
	Create(ctx context.Context, task NewTask) (Task, error)
	Get(ctx context.Context, id int64) (Task, error)
	// MarkRunning 把排队中的任务改成在查；返回这次有没有改到（已经不在排队，例如刚被取消了，就没改）。
	MarkRunning(ctx context.Context, id int64) (bool, error)
	// Finish 结束一个还在排队或在查的任务；返回这次有没有结束它（已经结束的不改：取消和查完同时到时，先到的算数）。
	Finish(ctx context.Context, id int64, status Status, conclusion string, sources []string, reason string) (bool, error)
	// AddCondition 给一个还在排队或在查的任务补一个条件；返回有没有加上（已经结束的不加）。
	AddCondition(ctx context.Context, id int64, condition string) (bool, error)
	// SetDepth 改一个还在排队或在查的任务查得多细；返回有没有改（已经结束的不改）。
	SetDepth(ctx context.Context, id int64, depth Depth) (bool, error)
	// SaveNotes 存下拿到的资料（同一个网址的换成新的）；任务已经结束的不存。任务结束时库里自己清掉。
	SaveNotes(ctx context.Context, id int64, notes []Note) error
	// Notes 是存下的资料，先拿到的在前。
	Notes(ctx context.Context, id int64) ([]Note, error)
	// Search 是某人的任务里问题、条件、结论含着 query 的（不分大小写，新的在前）。
	Search(ctx context.Context, person, query string, limit int) ([]Task, error)
	// SaveComparison 存下和上一次比的结果。
	SaveComparison(ctx context.Context, id int64, compared Comparison) error
	// SharedText、SaveShared 取、存能发给别人的一份；还没写过的是空的。
	SharedText(ctx context.Context, id int64) (title, text string, err error)
	SaveShared(ctx context.Context, id int64, title, text string) error
	// SaveSourceTitles 存下来源的标题（和 Finish 的 sources 一一对应）；只是给人看的，没存上不影响结论。
	SaveSourceTitles(ctx context.Context, id int64, titles []string) error
	// Active 是所有人排队中、在查的任务（按派出顺序）。
	Active(ctx context.Context) ([]Task, error)
	// Recent 是某人最近的任务（新的在前）。
	Recent(ctx context.Context, person string, limit int) ([]Task, error)
	// Unreported 是某人已经结束、还没告诉过的任务。
	Unreported(ctx context.Context, person string) ([]Task, error)
	// Board 是某人的任务板：排队中、在查的，加上已经结束、还没告诉过的（按派出顺序）。
	// 一次查询读出来，是同一时刻的快照：同一个任务不会既算在查、又算查完。
	Board(ctx context.Context, person string) ([]Task, error)
	MarkReported(ctx context.Context, ids ...int64) error
	// Rechecks 是后来把 id 这个再查一次的全部（再查的又再查的也算），按派出顺序。
	Rechecks(ctx context.Context, id int64) ([]Task, error)
	// Untold 是所有人已经结束、还没去告诉的任务（按派出顺序）：Finish 的同时记下，MarkTold 清掉。主人取消的不算。
	Untold(ctx context.Context) ([]Task, error)
	// MarkTold 记下去告诉过了；aloud = 说出来了（之后不再附在任务板上）。
	MarkTold(ctx context.Context, id int64, aloud bool) error
	// ResumeActive 在服务端启动时调用：上次没查完的（排队中、在查的）放回排队，按派出的顺序返回，接着查；重启过太多次、
	// 派出太久的不再接，标成被中断，返回有几个。
	ResumeActive(ctx context.Context) (resumed []Task, interrupted int, err error)
	// ErasePerson 删掉这个人的全部任务（彻底删账号时用）。
	ErasePerson(ctx context.Context, person string) error
	Close() error
}

// ErrTaskNotFound 表示没有这个任务。
var ErrTaskNotFound = errors.New("没有这个调查任务")

// OpenTaskStore 打开任务账本：path 是 SQLite 文件路径；空 = 只在内存里（服务端重启就没了）。
func OpenTaskStore(ctx context.Context, path string) (TaskStore, error) {
	db, err := sqliteschema.Open(ctx, path, migrationFiles, sqliteschema.Options{Migrate: taskMigrations})
	if err != nil {
		return nil, fmt.Errorf("打开调查任务账本: %w", err)
	}
	return &sqliteTaskStore{db: db}, nil
}

// 任务账本的表结构由迁移文件管理（sqliteschema）；迁移 2 要逐条转换来源，用 Go 写（task_store_migrations.go）。
//
//go:embed migrations/*.sql
var migrationFiles embed.FS

type sqliteTaskStore struct {
	db *sql.DB
}

const taskColumns = `id, person, question, status, conclusion, sources, stop_reason, created_at, finished_at, reported,
	conditions, source_titles, depth, private, tell_aloud, language, from_outside, previous_id, comparison,
	COALESCE((SELECT MAX(id) FROM research_tasks n WHERE n.previous_id = research_tasks.id), 0)`

func scanTasks(rows *sql.Rows) ([]Task, error) {
	defer rows.Close()
	var tasks []Task
	for rows.Next() {
		var task Task
		var status, sources, conditions, titles, comparison string
		var created, finished int64
		var reported, private int
		if err := rows.Scan(&task.ID, &task.Person, &task.Question, &status, &task.Conclusion, &sources, &task.StopReason,
			&created, &finished, &reported, &conditions, &titles, &task.Depth, &private, &task.TellAloud, &task.Language, &task.FromOutside,
			&task.PreviousID, &comparison, &task.NextID); err != nil {
			return nil, err
		}
		task.Status, task.StatusText = Status(status), Status(status).Label()
		if err := json.Unmarshal([]byte(sources), &task.Sources); err != nil {
			return nil, fmt.Errorf("解析调查 %d 的来源: %w", task.ID, err)
		}
		if err := errors.Join(json.Unmarshal([]byte(conditions), &task.Conditions), json.Unmarshal([]byte(titles), &task.SourceTitles)); err != nil {
			return nil, fmt.Errorf("解析调查 %d 补的条件、来源的标题: %w", task.ID, err)
		}
		if comparison != "" {
			if err := json.Unmarshal([]byte(comparison), &task.Compared); err != nil {
				return nil, fmt.Errorf("解析调查 %d 和上次比的: %w", task.ID, err)
			}
		}
		task.CreatedAt = time.Unix(created, 0)
		if finished > 0 {
			task.FinishedAt = time.Unix(finished, 0)
		}
		task.Reported, task.Private = reported != 0, private != 0
		if task.Depth = depthOf(task.Depth); task.Depth == DepthCareful {
			task.DepthText = "仔细查"
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

func (s *sqliteTaskStore) query(ctx context.Context, where string, args ...any) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+taskColumns+` FROM research_tasks `+where, args...)
	if err != nil {
		return nil, err
	}
	return scanTasks(rows)
}

func (s *sqliteTaskStore) Create(ctx context.Context, task NewTask) (Task, error) {
	question := strings.TrimSpace(task.Question)
	if question == "" {
		return Task{}, errors.New("要调查的问题不能为空")
	}
	conditions, err := json.Marshal(append([]string{}, task.Conditions...))
	if err != nil {
		return Task{}, err
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO research_tasks (person, question, status, created_at, depth, private, tell_aloud, language, from_outside, conditions, previous_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		task.Person, question, string(StatusQueued), time.Now().Unix(), string(depthOf(task.Depth)), task.Private, task.TellAloud, task.Language, task.FromOutside, string(conditions), task.PreviousID)
	if err != nil {
		return Task{}, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return Task{}, err
	}
	return s.Get(ctx, id)
}

func (s *sqliteTaskStore) Get(ctx context.Context, id int64) (Task, error) {
	tasks, err := s.query(ctx, `WHERE id = ?`, id)
	if err != nil {
		return Task{}, err
	}
	if len(tasks) == 0 {
		return Task{}, ErrTaskNotFound
	}
	return tasks[0], nil
}

func (s *sqliteTaskStore) Search(ctx context.Context, person, query string, limit int) ([]Task, error) {
	pattern := sqliteschema.ContainsPattern(query)
	return s.query(ctx, `WHERE person = ? AND (question LIKE ? ESCAPE '\' OR conclusion LIKE ? ESCAPE '\'
		OR EXISTS (SELECT 1 FROM json_each(conditions) c WHERE c.value LIKE ? ESCAPE '\')) ORDER BY id DESC LIMIT ?`, person, pattern, pattern, pattern, limit)
}

func (s *sqliteTaskStore) SaveComparison(ctx context.Context, id int64, compared Comparison) error {
	data, err := json.Marshal(compared)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE research_tasks SET comparison = ? WHERE id = ?`, string(data), id)
	return err
}

func (s *sqliteTaskStore) SharedText(ctx context.Context, id int64) (title, text string, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT share_title, share_text FROM research_tasks WHERE id = ?`, id).Scan(&title, &text)
	return title, text, err
}

func (s *sqliteTaskStore) SaveShared(ctx context.Context, id int64, title, text string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE research_tasks SET share_title = ?, share_text = ? WHERE id = ?`, title, text, id)
	return err
}

func (s *sqliteTaskStore) MarkRunning(ctx context.Context, id int64) (bool, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE research_tasks SET status = ? WHERE id = ? AND status = ?`,
		string(StatusRunning), id, string(StatusQueued))
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}

func (s *sqliteTaskStore) Finish(ctx context.Context, id int64, status Status, conclusion string, sources []string, reason string) (bool, error) {
	if sources == nil {
		sources = []string{}
	}
	encoded, err := json.Marshal(sources)
	if err != nil {
		return false, fmt.Errorf("编调查 %d 的来源: %w", id, err)
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE research_tasks SET status = ?, conclusion = ?, sources = ?, stop_reason = ?, finished_at = ?, untold = ?
		 WHERE id = ? AND status IN (?, ?)`,
		string(status), conclusion, string(encoded), reason, time.Now().Unix(), status != StatusCancelled, id,
		string(StatusQueued), string(StatusRunning))
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}

func (s *sqliteTaskStore) AddCondition(ctx context.Context, id int64, condition string) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE research_tasks SET conditions = json_insert(conditions, '$[#]', ?) WHERE id = ? AND status IN (?, ?)`,
		condition, id, string(StatusQueued), string(StatusRunning))
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}

func (s *sqliteTaskStore) SaveSourceTitles(ctx context.Context, id int64, titles []string) error {
	encoded, err := json.Marshal(titles)
	if err != nil {
		return fmt.Errorf("编调查 %d 的来源的标题: %w", id, err)
	}
	_, err = s.db.ExecContext(ctx, `UPDATE research_tasks SET source_titles = ? WHERE id = ?`, string(encoded), id)
	return err
}

func (s *sqliteTaskStore) Active(ctx context.Context) ([]Task, error) {
	return s.query(ctx, `WHERE status IN (?, ?) ORDER BY id`, string(StatusQueued), string(StatusRunning))
}

func (s *sqliteTaskStore) Recent(ctx context.Context, person string, limit int) ([]Task, error) {
	return s.query(ctx, `WHERE person = ? ORDER BY id DESC LIMIT ?`, person, limit)
}

func (s *sqliteTaskStore) Unreported(ctx context.Context, person string) ([]Task, error) {
	return s.query(ctx, `WHERE person = ? AND reported = 0 AND status NOT IN (?, ?, ?) ORDER BY id`,
		person, string(StatusQueued), string(StatusRunning), string(StatusCancelled))
}

func (s *sqliteTaskStore) Board(ctx context.Context, person string) ([]Task, error) {
	return s.query(ctx, `WHERE person = ? AND (status IN (?, ?) OR (reported = 0 AND status NOT IN (?, ?, ?))) ORDER BY id`,
		person, string(StatusQueued), string(StatusRunning), string(StatusQueued), string(StatusRunning), string(StatusCancelled))
}

func (s *sqliteTaskStore) MarkReported(ctx context.Context, ids ...int64) error {
	for _, id := range ids {
		if _, err := s.db.ExecContext(ctx, `UPDATE research_tasks SET reported = 1 WHERE id = ?`, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *sqliteTaskStore) Rechecks(ctx context.Context, id int64) ([]Task, error) {
	return s.query(ctx, `WHERE id IN (WITH RECURSIVE later(id) AS (SELECT id FROM research_tasks WHERE previous_id = ?
		UNION SELECT t.id FROM research_tasks t JOIN later ON t.previous_id = later.id) SELECT id FROM later) ORDER BY id`, id)
}

func (s *sqliteTaskStore) Untold(ctx context.Context) ([]Task, error) {
	return s.query(ctx, `WHERE untold = 1 ORDER BY id`)
}

func (s *sqliteTaskStore) MarkTold(ctx context.Context, id int64, aloud bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE research_tasks SET untold = 0, reported = MAX(reported, ?) WHERE id = ?`, aloud, id)
	return err
}

// 重启后还接不接着查。定值：
const (
	// maxRestarts 是一个任务最多接几次：它自己让服务端崩了的话，不能一直崩下去。连着发几次版也够
	maxRestarts = 3
	// maxResumeAge 是派出多久以内的才接：停机很久以后，主人多半早就不等了
	maxResumeAge = 24 * time.Hour
)

func (s *sqliteTaskStore) ResumeActive(ctx context.Context) ([]Task, int, error) {
	now := time.Now()
	result, err := s.db.ExecContext(ctx, `UPDATE research_tasks SET status = ?, stop_reason = ?, finished_at = ?, untold = 1
		WHERE status IN (?, ?) AND (restarts >= ? OR created_at < ?)`,
		string(StatusInterrupted), "服务端重启", now.Unix(), string(StatusQueued), string(StatusRunning), maxRestarts, now.Add(-maxResumeAge).Unix())
	if err != nil {
		return nil, 0, err
	}
	interrupted, err := result.RowsAffected()
	if err != nil {
		return nil, 0, err
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE research_tasks SET restarts = restarts + 1, status = ? WHERE status IN (?, ?)`,
		string(StatusQueued), string(StatusQueued), string(StatusRunning)); err != nil {
		return nil, int(interrupted), err
	}
	resumed, err := s.Active(ctx)
	return resumed, int(interrupted), err
}

func (s *sqliteTaskStore) SetDepth(ctx context.Context, id int64, depth Depth) (bool, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE research_tasks SET depth = ? WHERE id = ? AND status IN (?, ?)`,
		string(depth), id, string(StatusQueued), string(StatusRunning))
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}

// maxNotes 是一个任务最多存几份资料。定值：仔细的搜二十几次、每次五条，也到不了
const maxNotes = 200

func (s *sqliteTaskStore) SaveNotes(ctx context.Context, id int64, notes []Note) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, note := range notes {
		if _, err := tx.ExecContext(ctx, `INSERT INTO research_notes (task_id, address, url, title, snippet, content)
			SELECT id, ?1, ?2, ?3, ?4, ?5 FROM research_tasks WHERE id = ?6 AND status IN (?7, ?8)
				AND ((SELECT COUNT(*) FROM research_notes WHERE task_id = ?6) < ?9
					OR EXISTS (SELECT 1 FROM research_notes WHERE task_id = ?6 AND address = ?1))
			ON CONFLICT (task_id, address) DO UPDATE SET title = excluded.title, snippet = excluded.snippet, content = excluded.content`,
			webaddress.Key(note.URL), note.URL, note.Title, note.Snippet, note.Content, id, string(StatusQueued), string(StatusRunning), maxNotes); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *sqliteTaskStore) Notes(ctx context.Context, id int64) ([]Note, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT url, title, snippet, content FROM research_notes WHERE task_id = ? ORDER BY id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var notes []Note
	for rows.Next() {
		var note Note
		if err := rows.Scan(&note.URL, &note.Title, &note.Snippet, &note.Content); err != nil {
			return nil, err
		}
		notes = append(notes, note)
	}
	return notes, rows.Err()
}

func (s *sqliteTaskStore) Close() error { return s.db.Close() }

// ErasePerson 实现 TaskStore。
func (s *sqliteTaskStore) ErasePerson(ctx context.Context, person string) error {
	return sqliteschema.ErasePerson(ctx, s.db, person, `DELETE FROM research_tasks WHERE person = ?`)
}
