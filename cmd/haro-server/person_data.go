package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/backstory"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/dataexport"
	"github.com/bukahou/haro/internal/endpoint"
	"github.com/bukahou/haro/internal/realtimeproto"
	"github.com/bukahou/haro/internal/spending"
)

// 按人存数据的地方（彻底删账号时逐个删）的名字：每一处在建好时登记（tooling.personData），测试拿这张表对照
// 各存储的表结构里按人存的表，漏登记的会失败。
const (
	dataMemory        = "memory"        // 记忆（internal/notes）
	dataReminders     = "reminders"     // 提醒（internal/reminders）
	dataCalendar      = "calendar"      // 日程（internal/calendar）
	dataTodos         = "todos"         // 要办的（internal/todos）
	dataWatches       = "watches"       // 盯着的、每次看到了什么（internal/watches）
	dataBriefings     = "briefings"     // 出过哪一份简报、查到的天气（internal/briefing）
	dataResearch      = "research"      // 后台调查（internal/research）
	dataConversations = "conversations" // 对话、背景记录池、图片（internal/conversationstore + 图片文件）
	dataExpenses      = "expenses"      // 账目、小票、固定支出（internal/expenses + 原图）
	dataLedgerCare    = "ledgercare"    // 记账的提醒说过哪几件（internal/ledgercare）
	dataVoiceprints   = "voiceprints"   // 别的账号本人的声纹（haro-asr 的声纹目录）
	dataConnectors    = "connectors"    // 连接器和授权（internal/connectors）
	dataMail          = "outgoing_mail" // 起草的、发过的邮件（internal/outgoingmail）
	dataPersona       = "persona"       // 账号上次选的性格（internal/persona 的文件）
	dataSpending      = "spending"      // 花费：金额留着，不再对应到这个账号（internal/spending）
	dataExports       = "exports"       // 导出的那一份（internal/dataexport 的文件）
	dataServiceAlerts = "servicealerts" // 集群里的服务说的事（internal/servicealerts）
)

// conversationEraser 删一个人的对话：先让对话簿忘掉（内存里的不再写盘），再删图片、文件，最后删对话库里的（各条线程、完整记录、背景记录池）。
// 文件要在记录前面删：半路停了、有一张删不掉，记录都还在，下次接着删；反过来的话就再也没有谁知道那些文件是他的。
type conversationEraser struct {
	book      *brain.ConversationBook
	store     *conversationstore.SQLiteStore
	backstory *backstory.Service // nil = 没有背景记录池
	images    *attachments.Files // nil = 没有图片
}

func (e conversationEraser) ErasePerson(ctx context.Context, person string) error {
	if e.book != nil {
		e.book.Forget(person)
	}
	if e.images != nil {
		ids, err := e.store.EverySentFile(ctx, person)
		if err != nil {
			return err
		}
		if err := removeAll(e.images, ids); err != nil {
			return err
		}
	}
	erase := func() error { return e.store.ErasePerson(ctx, person) }
	if e.backstory != nil { // 后台正好在并的话，那份结果作废（不会删完又写回来）
		return e.backstory.Erase(ctx, person, erase)
	}
	return erase()
}

// removeAll 把这几个文件都删一遍；有删不掉的，删完别的再报错。
func removeAll(images *attachments.Files, ids []string) (failed error) {
	for _, id := range ids {
		if err := images.Remove(id); err != nil {
			failed = errors.Join(failed, fmt.Errorf("删文件 %s: %w", id, err))
		}
	}
	return failed
}

// exportEraser 删掉一个账号的导出（注销时已经删过一次）。
type exportEraser struct{ exports *dataexport.Service }

func (e exportEraser) ErasePerson(ctx context.Context, person string) error {
	account, owner, ok := accounts.ParsePerson(person)
	if !ok || !owner {
		return nil
	}
	return e.exports.Discard(ctx, account)
}

// spendingEraser 把一个账号的花费改记到「注销了的账号」名下：金额留着，每月总额对得上。
type spendingEraser struct{ ledger spending.Ledger }

func (e spendingEraser) ErasePerson(ctx context.Context, person string) error {
	account, owner, ok := accounts.ParsePerson(person)
	if !ok || !owner {
		return nil
	}
	return e.ledger.ForgetAccount(ctx, account)
}

// voiceprintEraser 删一个账号本人的声纹（经同一个 Pod 里的 haro-asr：它删盘上的、重新加载，立刻不再认）。
// 只删别的账号的本人（accounts.VoiceprintNameOf 写出来的那种）：管理员沿用的声纹名、访客（不登记声纹）不动。
type voiceprintEraser struct {
	asrURL string
	client *http.Client
}

func (e voiceprintEraser) ErasePerson(ctx context.Context, person string) error {
	if _, owner, ok := accounts.ParsePerson(person); !ok || !owner {
		return nil
	}
	address, err := endpoint.Join(e.asrURL, realtimeproto.VoiceprintPath, nil, accounts.VoiceprintNameOf(person))
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodDelete, address, nil)
	if err != nil {
		return err
	}
	response, err := e.client.Do(request)
	if err != nil {
		return fmt.Errorf("连 haro-asr 删声纹: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return fmt.Errorf("haro-asr 删声纹回了 %d", response.StatusCode)
	}
	return nil
}
