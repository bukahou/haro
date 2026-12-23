package changes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Log 是一个模块的改动记录，和它的数据在同一个库里。可以并发使用；同一样东西先读再改的，由模块自己排好先后。
type Log struct {
	db       *sql.DB
	kinds    []Kind
	subjects map[string]untypedSubject
	now      func() time.Time
}

// NewLog 建一个模块的改动记录：db 是它的库（打开时带上 Schema），kinds 是它管的几类，subjects 是它存的几种东西。
func NewLog(db *sql.DB, now func() time.Time, kinds []Kind, subjects ...Registration) *Log {
	log := &Log{db: db, kinds: kinds, subjects: map[string]untypedSubject{}, now: now}
	for _, registered := range subjects {
		log.subjects[registered.itemType] = registered.subject
	}
	return log
}

// Kinds 是这里管的几类。
func (l *Log) Kinds() []Kind { return slices.Clone(l.kinds) }

func (l *Log) subject(itemType string) (untypedSubject, error) {
	subject, ok := l.subjects[itemType]
	if !ok {
		return nil, fmt.Errorf("改动记录里有不认得的东西 %q", itemType)
	}
	return subject, nil
}

// Do 做一次改动：开一个事务交给 run，run 在里面照常改数据，动到的每一条在改之前先用 Recorder 说一声，最后返回这次改动是什么；
// 之后和记录一起提交。run 返回错误时什么都不改。什么都没变的不记（返回的 Change 没有编号），run 里做的照样提交。
func (l *Log) Do(ctx context.Context, run func(tx *sql.Tx, recorder *Recorder) (About, error)) (Change, error) {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return Change{}, err
	}
	defer func() { _ = tx.Rollback() }()
	recorder := &Recorder{log: l, tx: tx}
	about, err := run(tx, recorder)
	if err != nil {
		return Change{}, err
	}
	change, err := recorder.finish(ctx, about, "")
	if err != nil {
		return Change{}, err
	}
	if err := tx.Commit(); err != nil {
		return Change{}, err
	}
	notify(ctx, change)
	return change, nil
}

// Recorder 记下一次改动动到哪几条、改前是什么样。
type Recorder struct {
	log   *Log
	tx    *sql.Tx
	items []Item
	id    string // 见 ChangeID
	at    time.Time
}

// ChangeID 是这次改动的编号（没有实际变化、没记下来时就没有这一条）：要在同一个事务里把它写到别处时用，例如小票记着是哪次改动入的账。
func (r *Recorder) ChangeID() (string, error) {
	if r.id == "" {
		at := r.log.now().UTC().Truncate(time.Millisecond)
		id, err := newID(at)
		if err != nil {
			return "", err
		}
		r.id, r.at = id, at
	}
	return r.id, nil
}

// Watch 说一声马上要动这一条，记下它现在的样子（还没有的也可以：就是新建）。第一条是主要的。
func (r *Recorder) Watch(ctx context.Context, itemType, id string) error {
	subject, err := r.log.subject(itemType)
	if err != nil {
		return err
	}
	before, err := subject.current(ctx, r.tx, id)
	if err != nil {
		return err
	}
	r.items = append(r.items, Item{Type: itemType, ID: id, Before: before})
	return nil
}

// WatchNew 说一声刚建了这一条（编号由库给、建之前说不出来的）。
func (r *Recorder) WatchNew(itemType, id string) {
	r.items = append(r.items, Item{Type: itemType, ID: id})
}

// finish 取每一条改后的样子，去掉没变的，存成一条改动；都没变时不存。
func (r *Recorder) finish(ctx context.Context, about About, undoes string) (Change, error) {
	if len(r.items) == 0 {
		return Change{}, errors.New("改动没有写明动了哪几条")
	}
	var items []Item
	for _, item := range r.items {
		subject, err := r.log.subject(item.Type)
		if err != nil {
			return Change{}, err
		}
		if item.After, err = subject.current(ctx, r.tx, item.ID); err != nil {
			return Change{}, err
		}
		if !same(item.Before, item.After) {
			item.Current = item.After
			items = append(items, item)
		}
	}
	if len(items) == 0 {
		return Change{}, nil
	}
	if !slices.Contains(r.log.kinds, about.Kind) || about.Action == "" {
		return Change{}, fmt.Errorf("改动没有写明白是哪一类、做了什么：%q %q", about.Kind, about.Action)
	}
	id, err := r.ChangeID()
	if err != nil {
		return Change{}, err
	}
	change := Change{ID: id, Person: about.Person, Actor: about.Actor, Kind: about.Kind, Action: about.Action, Scope: about.Scope,
		Occurrence: about.Occurrence, At: r.at, Undoes: undoes, Items: items}
	if about.Extra != nil {
		if change.Extra, err = json.Marshal(about.Extra); err != nil {
			return Change{}, err
		}
	}
	if err := insert(ctx, r.tx, change); err != nil {
		return Change{}, err
	}
	if err := r.log.inspect(ctx, r.tx, &change); err != nil {
		return Change{}, err
	}
	return change, nil
}

// List 列出 viewer 看得到的改动（新的在前），每条带着现在怎样、能不能撤。
func (l *Log) List(ctx context.Context, viewer Viewer, query Query) ([]Change, error) {
	kinds := l.kinds
	if len(query.Kinds) > 0 {
		kinds = slices.DeleteFunc(slices.Clone(l.kinds), func(kind Kind) bool { return !slices.Contains(query.Kinds, kind) })
	}
	if len(kinds) == 0 {
		return nil, nil
	}
	return l.read(ctx, viewer, func(tx *sql.Tx) ([]Change, error) { return selectList(ctx, tx, viewer.Owners, kinds, query) })
}

// Get 是 viewer 看得到的一次改动；没有、看不到时 ErrNotFound。
func (l *Log) Get(ctx context.Context, viewer Viewer, id string) (Change, error) {
	found, err := l.read(ctx, viewer, func(tx *sql.Tx) ([]Change, error) { return selectOne(ctx, tx, viewer.Owners, l.kinds, id) })
	if err != nil {
		return Change{}, err
	}
	if len(found) == 0 {
		return Change{}, ErrNotFound
	}
	return found[0], nil
}

// read 在一个只读的事务里读几条改动，逐条和现在比。
func (l *Log) read(ctx context.Context, viewer Viewer, load func(tx *sql.Tx) ([]Change, error)) ([]Change, error) {
	if len(viewer.Owners) == 0 {
		return nil, nil
	}
	tx, err := l.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	list, err := load(tx)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if err := l.inspect(ctx, tx, &list[i]); err != nil {
			return nil, err
		}
	}
	return list, nil
}
