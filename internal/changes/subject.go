package changes

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// Subject 是一种会改的东西，由存它的模块实现。T 是它的样子（能编成 JSON 的结构体）：主人看得到、改得了的都在里面，
// 更新时间、向量这类不算。以后给 T 加字段时，旧记录里没有的按零值比：零值要表示「没有 / 不是」。
//
// 三个方法都在给的事务里做，⛔ 不碰库的句柄、不碰别的模块的库。
type Subject[T any] interface {
	// Current 是这一条现在的样子；没有（没建过、删掉了、彻底删掉了）返回 nil。
	Current(ctx context.Context, tx *sql.Tx, id string) (*T, error)
	// Check 判断现在能不能把这一条写成 target 的样子（nil = 删掉），不能时返回原因（ErrExpired、ErrPast……）；
	// until 是最晚到什么时候还能，零值 = 不限。
	Check(ctx context.Context, tx *sql.Tx, id string, target *T) (until time.Time, err error)
	// Write 把这一条写成 target 的样子；nil = 删掉（和主人删它一样：能找回来的那种）。行已经彻底没了时返回 ErrExpired。
	Write(ctx context.Context, tx *sql.Tx, id string, target *T) error
}

// Registration 是登记到 Log 里的一种东西。
type Registration struct {
	itemType string
	subject  untypedSubject
}

// Register 登记一种东西：itemType 是它的名字，存进库里，⛔ 不能改。
func Register[T any](itemType string, subject Subject[T]) Registration {
	return Registration{itemType: itemType, subject: jsonSubject[T]{subject}}
}

// untypedSubject 是样子写成 JSON 的 Subject：记录、比较、撤销都在这一层做，不用知道是哪一种东西。
type untypedSubject interface {
	current(ctx context.Context, tx *sql.Tx, id string) (json.RawMessage, error)
	check(ctx context.Context, tx *sql.Tx, id string, target json.RawMessage) (time.Time, error)
	write(ctx context.Context, tx *sql.Tx, id string, target json.RawMessage) error
	// normalize 把存着的样子按现在的结构重写一遍：以前的版本记的（少几个字段）也比得了
	normalize(state json.RawMessage) (json.RawMessage, error)
}

type jsonSubject[T any] struct{ subject Subject[T] }

func (s jsonSubject[T]) current(ctx context.Context, tx *sql.Tx, id string) (json.RawMessage, error) {
	state, err := s.subject.Current(ctx, tx, id)
	if err != nil || state == nil {
		return nil, err
	}
	return json.Marshal(state)
}

func (s jsonSubject[T]) check(ctx context.Context, tx *sql.Tx, id string, target json.RawMessage) (time.Time, error) {
	state, err := decode[T](target)
	if err != nil {
		return time.Time{}, err
	}
	return s.subject.Check(ctx, tx, id, state)
}

func (s jsonSubject[T]) write(ctx context.Context, tx *sql.Tx, id string, target json.RawMessage) error {
	state, err := decode[T](target)
	if err != nil {
		return err
	}
	return s.subject.Write(ctx, tx, id, state)
}

func (s jsonSubject[T]) normalize(state json.RawMessage) (json.RawMessage, error) {
	decoded, err := decode[T](state)
	if err != nil || decoded == nil {
		return nil, err
	}
	return json.Marshal(decoded)
}

// decode 解一个样子；nil 还是 nil。
func decode[T any](state json.RawMessage) (*T, error) {
	if state == nil {
		return nil, nil
	}
	decoded := new(T)
	if err := json.Unmarshal(state, decoded); err != nil {
		return nil, fmt.Errorf("改动记录里的样子解不开: %w", err)
	}
	return decoded, nil
}

// same 比两个样子（都按现在的结构重写过）；nil 只和 nil 一样。
func same(a, b json.RawMessage) bool {
	return (a == nil) == (b == nil) && bytes.Equal(a, b)
}
