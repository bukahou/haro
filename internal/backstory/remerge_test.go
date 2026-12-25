package backstory

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/conversationstore"
)

// recordingMerger 记下每次交给代理的几轮；during（有的话）在代理整理的那段时间里做一件事，只做一次。
type recordingMerger struct {
	fakeMerger
	merged []conversationstore.FoundTurn
	during func()
}

func (m *recordingMerger) Merge(ctx context.Context, kept, current []Entry, turns []conversationstore.FoundTurn) ([]Entry, error) {
	m.merged = append(m.merged, turns...)
	if during := m.during; during != nil && len(turns) > 0 {
		m.during = nil
		during()
	}
	return m.fakeMerger.Merge(ctx, kept, current, turns)
}

func (m *recordingMerger) seqs() []int64 {
	var seqs []int64
	for _, turn := range m.merged {
		seqs = append(seqs, turn.Seq)
	}
	m.merged = nil
	return seqs
}

// remergeFixture：第 1 轮在语音那条，第 2 轮在一个旧话题里，之后的都在语音那条；全部并过、整理过。
type remergeFixture struct {
	t       *testing.T
	store   *conversationstore.SQLiteStore
	service *Service
	merger  *recordingMerger
	now     time.Time
}

func newRemergeFixture(t *testing.T, last int) *remergeFixture {
	t.Helper()
	store, err := conversationstore.OpenSQLite(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.CreateThread(t.Context(), "主人", "old", false, time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	voice := []int{1}
	for seq := 3; seq <= last; seq++ {
		voice = append(voice, seq)
	}
	saveTurns(t, store, "主人", "old", 2)
	saveTurns(t, store, "主人", brain.VoiceThread, voice...)
	f := &remergeFixture{t: t, store: store, merger: &recordingMerger{}, now: turnAt(last).Add(2 * time.Hour)}
	if f.service, err = Open(t.Context(), store, f.merger, time.Hour, quiet); err != nil {
		t.Fatal(err)
	}
	f.service.now = func() time.Time { return f.now }
	f.ticks()
	if merged := f.merger.seqs(); int64(last) != f.view().MergedSeq || !slices.Contains(merged, 2) {
		t.Fatalf("对照：先都并进去：%v", merged)
	}
	return f
}

// ticks 过几个检查的间隔（够把要并的几批都并完）。
func (f *remergeFixture) ticks() {
	f.t.Helper()
	for range 5 {
		f.service.Tick(f.t.Context())
		f.now = f.now.Add(checkEvery)
	}
}

func (f *remergeFixture) view() conversationstore.Backstory {
	f.t.Helper()
	view, _, err := f.service.View(f.t.Context(), "主人")
	if err != nil {
		f.t.Fatal(err)
	}
	return view
}

// revise 换掉旧话题里第 2 轮的回答。
func (f *remergeFixture) revise(answer string) {
	f.t.Helper()
	record, _, err := f.store.LoadConversation("主人", "old")
	if err != nil {
		f.t.Fatal(err)
	}
	previous := record.History[0]
	record.History[0].Messages = []brain.ChatMessage{previous.Messages[0], {Role: brain.RoleAssistant, Text: answer}}
	record.History[0].AnsweredAt = f.now
	if err := f.store.ReviseTurn(record, 2, &previous); err != nil {
		f.t.Fatal(err)
	}
}

// 换了旧话题里一轮的回答：闲下来以后只把这一轮照新的再并一次，之后的几十轮不重来，主人删掉的条目不回来。
func TestRevisedTurnIsMergedAlone(t *testing.T) {
	f := newRemergeFixture(t, 100)
	deleted := f.view().Items
	for _, item := range deleted {
		if err := f.service.Delete(t.Context(), "主人", item.ID); err != nil {
			t.Fatal(err)
		}
	}
	f.revise("换过的回答")
	f.service.Tick(t.Context())
	if merged := f.merger.seqs(); len(merged) != 0 {
		t.Errorf("刚换完、还没闲下来：不并，%v", merged)
	}
	f.now = f.now.Add(2 * time.Hour)
	f.service.Tick(t.Context())
	if len(f.merger.merged) != 1 || !f.merger.merged[0].Remerge || f.merger.merged[0].Messages[1].Text != "换过的回答" {
		t.Errorf("照新的回答并：%+v", f.merger.merged)
	}
	f.ticks()
	if merged := f.merger.seqs(); !slices.Equal(merged, []int64{2}) {
		t.Errorf("只换了第 2 轮，重新并了：%v", merged)
	}
	if view := f.view(); view.MergedSeq != 100 || len(view.Items) != 1 || view.Items[0].Sources[0].Seq != 2 {
		t.Errorf("并到第几轮不往回退，删掉的不回来：%+v", view)
	}
	saveTurns(t, f.store, "主人", brain.VoiceThread, 101)
	f.now = turnAt(101).Add(30 * time.Hour)
	f.ticks()
	if merged := f.merger.seqs(); !slices.Equal(merged, []int64{101}) {
		t.Errorf("新的一轮照常并：%v", merged)
	}
}

// 主人删过从这一轮来的条目：这一轮换了回答也不再并，删掉的不回来。先换回答、还没并的时候删，也一样。
func TestDeletedItemStaysDeletedAfterRevision(t *testing.T) {
	for name, deleteFirst := range map[string]bool{"先删": true, "先换回答": false} {
		t.Run(name, func(t *testing.T) {
			f := newRemergeFixture(t, 2)
			items := f.view().Items
			if len(items) != 1 || items[0].Sources[0].Seq != 2 { // 整理时只留最后一条（见 fakeMerger）
				t.Fatalf("对照：%+v", items)
			}
			if !deleteFirst {
				f.revise("换过的回答")
			}
			if err := f.service.Delete(t.Context(), "主人", items[0].ID); err != nil {
				t.Fatal(err)
			}
			if deleteFirst {
				f.revise("换过的回答")
			}
			f.now = f.now.Add(2 * time.Hour)
			f.ticks()
			if merged := f.merger.seqs(); len(merged) != 0 || len(f.view().Items) != 0 {
				t.Errorf("又并了 %v，条目：%+v", merged, f.view().Items)
			}
		})
	}
}

// 代理正在并的时候换了回答：并进去的是旧的，之后只把这一轮照新的再并；没换的不重来。第一次并、重新并的时候都一样。
func TestRevisedWhileMerging(t *testing.T) {
	f := newRemergeFixture(t, 5)
	f.revise("第二份")
	f.now = f.now.Add(2 * time.Hour)
	f.merger.during = func() { f.revise("第三份") }
	f.service.Tick(t.Context())
	f.now = f.now.Add(2 * time.Hour)
	f.ticks()
	var answers []string
	for _, turn := range f.merger.merged {
		answers = append(answers, turn.Messages[1].Text)
	}
	if merged := f.merger.seqs(); !slices.Equal(merged, []int64{2, 2}) || !slices.Equal(answers, []string{"第二份", "第三份"}) {
		t.Errorf("%v %v", merged, answers)
	}

	store, err := conversationstore.OpenSQLite(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	saveTurns(t, store, "主人", "old", 2)
	saveTurns(t, store, "主人", brain.VoiceThread, 1, 3)
	f.store, f.merger = store, &recordingMerger{}
	f.merger.during = func() { f.revise("第二份") }
	if f.service, err = Open(t.Context(), store, f.merger, time.Hour, quiet); err != nil {
		t.Fatal(err)
	}
	f.service.now = func() time.Time { return f.now }
	f.service.Tick(t.Context())
	f.now = f.now.Add(2 * time.Hour)
	f.ticks()
	if merged := f.merger.seqs(); !slices.Equal(merged, []int64{1, 2, 3, 2}) || f.view().MergedSeq != 3 {
		t.Errorf("第一次并的时候换了：%v", merged)
	}
}

// 重新并的那一轮写明只照新的回答更正（主人说的已经并过、可能删过）；平常的几轮不写。
func TestDescribeMarksRemergedTurns(t *testing.T) {
	turn := func(seq int64, remerge bool) conversationstore.FoundTurn {
		return conversationstore.FoundTurn{RecordedTurn: conversationstore.RecordedTurn{Seq: seq, Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "话"}}},
			Remerge: remerge}
	}
	text := describe(nil, nil, []conversationstore.FoundTurn{turn(2, true), turn(7, false)})
	if !strings.Contains(text, "第 2 轮"+remergeNote+"\n") || !strings.Contains(text, "第 7 轮\n") {
		t.Error(text)
	}
}

// 只能跟本人说的（信里写了什么）不交去整理：背景每一轮都带着，没认出是本人的那几轮也带。主人自己说的照交。
func TestDescribeLeavesOutOwnerOnlyAnswers(t *testing.T) {
	text := describe(nil, nil, []conversationstore.FoundTurn{{RecordedTurn: conversationstore.RecordedTurn{Seq: 2, Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "房东来信了吗"},
		{Role: brain.RoleAssistant, Text: "是九万的事，再查查", OwnerOnlyCalls: true}, {Role: brain.RoleAssistant, Text: "房东说涨到九万", OwnerOnly: true}, {Role: brain.RoleAssistant, Text: "别的照常"}}}}})
	if strings.Contains(text, "九万") || !strings.Contains(text, "主人：房东来信了吗") || !strings.Contains(text, "haro：别的照常") {
		t.Error(text)
	}
}
