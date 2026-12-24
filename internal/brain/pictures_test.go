package brain_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"iter"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/llm"
	"github.com/bukahou/haro/internal/realtimeproto"
)

// pictureShelf 是放在内存里的图片文件。
type pictureShelf map[string][]byte

func (s pictureShelf) Read(id string) ([]byte, error) {
	if data, ok := s[id]; ok {
		return data, nil
	}
	return nil, fs.ErrNotExist
}

// sent 是主人这句带的几张图：编号照给的，图片本身是「图」加编号；同时放上架子。
func (s pictureShelf) sent(ids ...string) []brain.Picture {
	pictures := make([]brain.Picture, 0, len(ids))
	for _, id := range ids {
		s[id] = []byte("图" + id)
		pictures = append(pictures, brain.Picture{JPEG: s[id], Attachment: brain.Attachment{ID: id, Width: 1176, Height: 1568, Bytes: 300 << 10}})
	}
	return pictures
}

// picturesIn 是这次请求里每条带图的消息：文字、几张图。后面接着的编号要正好是这几张、按顺序（不对的原样留在文字里），对的不列出来。
func picturesIn(request braintest.Request) []string {
	var shown []string
	for _, message := range request.Messages {
		if len(message.Images) == 0 {
			continue
		}
		var images []string
		for _, image := range message.Images {
			images = append(images, string(image))
		}
		numbers := "（图的编号，按顺序：" + strings.ReplaceAll(strings.Join(images, "、"), "图", "") + "。只在调用工具时用，不要念给主人）"
		text := strings.TrimSuffix(strings.TrimSuffix(message.Text, numbers), "\n")
		shown = append(shown, text+"｜"+strings.Join(images, "、"))
	}
	return shown
}

func pictureBook(t *testing.T, store brain.ConversationStore, shelf pictureShelf) *brain.ConversationBook {
	t.Helper()
	book := brain.NewConversationBook(store, brain.Options{}, quiet)
	if shelf != nil {
		book.ShowPicturesFrom(shelf)
	}
	return book
}

// 以前几轮发的图，之后的每一轮照样带给模型（和当时那句话一起、按顺序）；同一段历史每次带的一模一样，提示词缓存才接得上。
func TestHistoryKeepsShowingPictures(t *testing.T) {
	store, shelf := openTestConversations(t), pictureShelf{}
	book := pictureBook(t, store, shelf)
	model := braintest.NewModel(t, braintest.Say("一只猫、一只狗。"), braintest.Say("猫。"), braintest.Say("狗。"))
	for _, input := range []brain.TextInput{
		{Text: "这两张是什么", Pictures: shelf.sent("a", "b")}, {Text: "第一张再说一遍"}, {Text: "第二张呢"},
	} {
		input.Person, input.Language = "主人", "zh"
		textInput(t, newTextSession(t, book, model, "t1", nil, nil), input)
	}
	requests := model.Requests()
	for i, request := range requests {
		if got := picturesIn(request); !slices.Equal(got, []string{"这两张是什么｜图a、图b"}) {
			t.Errorf("第 %d 次请求带的图：%v", i+1, got)
		}
	}
	const firstTurn = 3 // 时间标记、主人的话（带图）、回答
	if !reflect.DeepEqual(requests[1].Messages[:firstTurn], requests[2].Messages[:firstTurn]) {
		t.Errorf("同一段历史两次带的不一样：\n%+v\n%+v", requests[1].Messages[:firstTurn], requests[2].Messages[:firstTurn])
	}
	record, _, _ := store.LoadConversation("主人", "t1")
	data, _ := json.Marshal(record.History[0].Messages[0])
	if want := `{"role":"user","text":"这两张是什么","attachment":"a","attachments":[{"id":"a","width":1176,"height":1568,"bytes":307200},` +
		`{"id":"b","width":1176,"height":1568,"bytes":307200}]}`; string(data) != want {
		t.Errorf("存进历史的（第一张照旧写在原来的字段里，旧版读得到）：\n%s\n应为\n%s", data, want)
	}
}

// 工具按编号认图：只认这次请求里模型看得到的；没带上图的、编造的认不出来。
func TestShownPicture(t *testing.T) {
	long := "3fa9c1d27788aabb3fa9c1d27788aabb"
	ctx := brain.WithTranscript(t.Context(), []brain.ChatMessage{
		{Role: brain.RoleUser, Attachments: []brain.Attachment{{ID: long, Width: 10}, {ID: "b"}}, Images: [][]byte{{1}, {2}}},
		{Role: brain.RoleUser, Attachments: []brain.Attachment{{ID: "withheld"}}}})
	if picture, ok := brain.ShownPicture(ctx, "3fa9c1d2"); !ok || picture.ID != long || picture.Number() != "3fa9c1d2" {
		t.Errorf("%+v %v", picture, ok)
	}
	for _, number := range []string{"", "withheld", long, "3fa9c1d3"} {
		if picture, ok := brain.ShownPicture(ctx, number); ok {
			t.Errorf("%q 不该认得出：%+v", number, picture)
		}
	}
}

// 旧版写的历史（只有一张、只有编号）照样带图；文件没了的写明没带上，不影响这一轮。
func TestPicturesFromOldRecordsAndMissingFiles(t *testing.T) {
	store, shelf := openTestConversations(t), pictureShelf{"old": []byte("图old"), "b": []byte("图b")}
	var one, gone, some brain.ChatMessage
	for text, message := range map[string]*brain.ChatMessage{
		`{"role":"user","text":"旧版发的","attachment":"old"}`:                                            &one,
		`{"role":"user","text":"文件没了的","attachment":"lost"}`:                                          &gone,
		`{"role":"user","text":"少了一张的","attachment":"lost","attachments":[{"id":"lost"},{"id":"b"}]}`: &some,
	} {
		if err := json.Unmarshal([]byte(text), message); err != nil {
			t.Fatal(err)
		}
	}
	record := brain.ConversationRecord{Person: "主人", Thread: "t1", TurnCount: 3, UpdatedAt: time.Now()}
	for i, message := range []brain.ChatMessage{one, gone, some} {
		record.History = append(record.History, brain.ConversationTurn{Seq: i + 1, At: time.Now().Add(time.Duration(i-3) * time.Minute),
			Messages: []brain.ChatMessage{message, {Role: brain.RoleAssistant, Text: "好。"}}})
	}
	if err := store.SaveConversation(record); err != nil {
		t.Fatal(err)
	}
	model := braintest.NewModel(t, braintest.Say("在。"))
	textInput(t, newTextSession(t, pictureBook(t, store, shelf), model, "t1", nil, nil), brain.TextInput{Text: "在吗", Person: "主人", Language: "zh"})
	if got := picturesIn(model.LastRequest()); !slices.Equal(got, []string{"旧版发的｜图old", "少了一张的\n（当时发了 2 张图，有 1 张已经没有了）｜图b"}) {
		t.Errorf("带的图：%q", got)
	}
	if text := model.LastRequest().Messages[4].Text; text != "文件没了的\n（当时发了 1 张图，这里没有带上）" {
		t.Errorf("文件没了的那句：%q", text)
	}
}

// 历史里的图有上限，新的优先：超过了从最早的一轮起不再带、写明当时有几张；一次多去几张，之后的几轮历史不再变；重启以后还是一样。
func TestOldPicturesAreLeftOutOverTheLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conversations.db")
	shelf := pictureShelf{}
	model := braintest.NewModel(t)
	carried := func() []string { // 最后一次请求带的历史里每一轮还有几张
		var counts []string
		for _, message := range model.LastRequest().Messages {
			if message.Role == brain.RoleUser && !message.Synthetic && strings.HasPrefix(message.Text, "看") {
				counts = append(counts, fmt.Sprintf("%s:%d", strings.Split(message.Text, "\n")[0], len(message.Images)))
			}
		}
		return counts
	}
	store, err := conversationstore.OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	book := pictureBook(t, store, shelf)
	say := func(text string, pictures ...string) braintest.Request {
		t.Helper()
		textInput(t, newTextSession(t, book, model.Then(braintest.Say("好。")), "t1", nil, nil),
			brain.TextInput{Text: text, Pictures: shelf.sent(pictures...), Person: "主人", Language: "zh"})
		return model.LastRequest()
	}
	for i := range 3 {
		say(fmt.Sprintf("看%d", i), fmt.Sprintf("%d-1", i), fmt.Sprintf("%d-2", i), fmt.Sprintf("%d-3", i), fmt.Sprintf("%d-4", i), fmt.Sprintf("%d-5", i))
	}
	say("看3", "3-1") // 历史正好 15 张：都带着，加上这一张
	if got := carried(); !slices.Equal(got, []string{"看0:5", "看1:5", "看2:5", "看3:1"}) {
		t.Errorf("没超过上限时都带着：%v", got)
	}
	before := say("聊别的") // 历史 16 张：超过了，去到 8 张以内
	if got := carried(); !slices.Equal(got, []string{"看0:0", "看1:0", "看2:5", "看3:1"}) {
		t.Errorf("超过上限：%v", got)
	}
	if text := before.Messages[1].Text; text != "看0\n（当时发了 5 张图，这里没有带上）" {
		t.Errorf("没带上的写明：%q", text)
	}
	say("看4", "4-1", "4-2") // 又发了两张：在上限以内，以前的几轮不再变
	after := say("再聊")
	if got := carried(); !slices.Equal(got, []string{"看0:0", "看1:0", "看2:5", "看3:1", "看4:2"}) {
		t.Errorf("又发了两张：%v", got)
	}
	const fourTurns = 4 * 3
	if !reflect.DeepEqual(before.Messages[:fourTurns], after.Messages[:fourTurns]) {
		t.Error("前四轮带的应该一模一样（提示词缓存）")
	}
	_ = store.Close()

	if store, err = conversationstore.OpenSQLite(t.Context(), path); err != nil { // 服务端重启
		t.Fatal(err)
	}
	defer store.Close()
	book = pictureBook(t, store, shelf)
	if restarted := say("还在吗"); !reflect.DeepEqual(restarted.Messages[:fourTurns], after.Messages[:fourTurns]) {
		t.Errorf("重启以后应该一样：%v", carried())
	}
}

// 家里说话也带 App 里在语音那条对话里发的图，但最多一句话的量（每次请求都要整个传一遍）；最近带图的一轮总是留着。
func TestVoiceConversationCarriesFewPictures(t *testing.T) {
	store, shelf := openTestConversations(t), pictureShelf{}
	book := pictureBook(t, store, shelf)
	typing := braintest.NewModel(t, braintest.Say("好。"), braintest.Say("好。"))
	textInput(t, newTextSession(t, book, typing, brain.VoiceThread, nil, nil), brain.TextInput{Text: "早的", Person: "主人", Pictures: shelf.sent("a", "b")})
	textInput(t, newTextSession(t, book, typing, brain.VoiceThread, nil, nil),
		brain.TextInput{Text: "新的", Person: "主人", Pictures: shelf.sent("c", "d", "e", "f", "g")})
	home := braintest.NewModel(t, braintest.Say("第二张是狗。"))
	k := newTalker(t, brain.Components{Front: brain.Agent{Model: home}, Synthesizer: oneSecondSynth{}, Conversations: book}, brain.Options{})
	k.owner("第二张是什么")
	if got := picturesIn(home.LastRequest()); !slices.Equal(got, []string{"新的｜图c、图d、图e、图f、图g"}) {
		t.Errorf("家里带的图：%q", got)
	}
}

// fewPicturesModel 是请求里图片超过 limit 张就整个拒绝的模型服务。
type fewPicturesModel struct {
	*braintest.Model
	limit, rejected int
}

func (m *fewPicturesModel) StreamReply(ctx context.Context, request brain.ChatRequest) iter.Seq2[brain.ReplyDelta, error] {
	images := 0
	for _, message := range request.Messages {
		images += len(message.Images)
	}
	if images > m.limit {
		m.rejected++
		return func(yield func(brain.ReplyDelta, error) bool) {
			yield(brain.ReplyDelta{}, fmt.Errorf("%w: too many images", brain.ErrRequestRejected))
		}
	}
	return m.Model.StreamReply(ctx, request)
}

// 带着以前的图被拒收：去掉它们再问一次（这一句自己的图照带），收了就记住，之后（重启以后也是）不再带、也不再被拒。
func TestRejectedPicturesDoNotPoisonTheConversation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conversations.db")
	shelf := pictureShelf{}
	model := &fewPicturesModel{limit: 2, Model: braintest.NewModel(t, braintest.Say("好。"), braintest.Say("好。"), braintest.Say("好。"), braintest.Say("好。"))}
	run := func(inputs ...brain.TextInput) {
		t.Helper()
		store, err := conversationstore.OpenSQLite(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		book := pictureBook(t, store, shelf)
		for _, input := range inputs {
			input.Person, input.Language = "主人", "zh"
			session := newTextSession(t, book, model, "t1", nil, nil)
			events := textInput(t, session, input)
			_ = session.Close()
			if done := events[len(events)-1].(realtimeproto.ResponseDone); done.Status != realtimeproto.StatusCompleted {
				t.Errorf("「%s」没答成：%+v", input.Text, done)
			}
		}
	}
	run(brain.TextInput{Text: "第一句", Pictures: shelf.sent("a", "b")}, brain.TextInput{Text: "第二句", Pictures: shelf.sent("c")})
	if got := picturesIn(model.LastRequest()); model.rejected != 1 || !slices.Equal(got, []string{"第二句｜图c"}) {
		t.Errorf("补救：拒收 %d 次，带的图 %q", model.rejected, got)
	}
	run(brain.TextInput{Text: "第三句"}, brain.TextInput{Text: "第四句"})
	if got := picturesIn(model.LastRequest()); model.rejected != 1 || !slices.Equal(got, []string{"第二句｜图c"}) {
		t.Errorf("之后：拒收 %d 次，带的图 %q", model.rejected, got)
	}
}

// refusesPictureModel 是看到某张图就由安全审核拒答的模型。
type refusesPictureModel struct {
	*braintest.Model
	picture string
	refused int
}

func (m *refusesPictureModel) StreamReply(ctx context.Context, request brain.ChatRequest) iter.Seq2[brain.ReplyDelta, error] {
	for _, message := range request.Messages {
		for _, image := range message.Images {
			if string(image) == m.picture {
				m.refused++
				return func(yield func(brain.ReplyDelta, error) bool) {
					yield(brain.ReplyDelta{}, &llm.RefusalError{Category: "x"})
				}
			}
		}
	}
	return m.Model.StreamReply(ctx, request)
}

// 发了一张模型拒答的图：那一句拒答；之后没带图的，去掉以前的图再问一次就答得了，也不再带它们。这一句自己的图引起的不去掉。
func TestRefusedPictureDoesNotPoisonTheConversation(t *testing.T) {
	shelf := pictureShelf{}
	book := pictureBook(t, openTestConversations(t), shelf)
	bad := shelf.sent("bad")
	model := &refusesPictureModel{picture: string(shelf["bad"]), Model: braintest.NewModel(t, braintest.Say("好。"), braintest.Say("好。"))}
	for i, step := range []struct {
		input             brain.TextInput
		refused, answered int // 到这一句为止一共拒答几次、答了几次
	}{
		{brain.TextInput{Text: "第一句", Pictures: bad}, 1, 0},
		{brain.TextInput{Text: "第二句"}, 2, 1},
		{brain.TextInput{Text: "第三句"}, 2, 2},
	} {
		step.input.Person, step.input.Language = "主人", "zh"
		session := newTextSession(t, book, model, "t1", nil, nil)
		textInput(t, session, step.input)
		_ = session.Close()
		if answered := len(model.Requests()); model.refused != step.refused || answered != step.answered {
			t.Errorf("第 %d 句以后：拒答 %d 次、答了 %d 次", i+1, model.refused, answered)
		}
	}
}

// 只发图、一个字没写：照样答，模型看得到附注；历史里那句是空的，摘要里写明发了几张。
func TestOnlyPictures(t *testing.T) {
	store, shelf := openTestConversations(t), pictureShelf{}
	book := pictureBook(t, store, shelf)
	model := braintest.NewModel(t, braintest.Say("是只猫。"))
	events := textInput(t, newTextSession(t, book, model, "t1", nil, nil), brain.TextInput{Person: "主人", Language: "zh", Pictures: shelf.sent("a", "b")})
	if done := events[len(events)-1].(realtimeproto.ResponseDone); done.Status != realtimeproto.StatusCompleted {
		t.Fatalf("没答成：%+v", done)
	}
	request := model.LastRequest()
	if last := picturesIn(request); !slices.Equal(last, []string{"｜图a、图b"}) {
		t.Errorf("主人这句：%q", last)
	}
	if note := request.Messages[len(request.Messages)-2]; !note.Synthetic || !strings.Contains(note.Text, "只发了 2 张图") {
		t.Errorf("附注：%+v", note)
	}
	for said, want := range map[string]string{brain.OwnerWords("", 2, 0): "（只发了 2 张图，没有写字）", brain.OwnerWords("这是什么", 1, 0): "（发了 1 张图）这是什么",
		brain.OwnerWords("你好", 0, 0): "你好", brain.OwnerWords("比一比", 1, 2): "（发了 1 张图、2 份文件）比一比", brain.OwnerWords(" ", 0, 1): "（只发了 1 份文件，没有写字）"} {
		if said != want {
			t.Errorf("%q 应为 %q", said, want)
		}
	}
}

// 掉出窗口的几轮压进摘要：当时发了几张图写给写摘要的模型看；之后的请求里那几张图不再带。
func TestSummaryMentionsPictures(t *testing.T) {
	store, shelf := openTestConversations(t), pictureShelf{}
	options := brain.Options{CompactContextTokens: 1000}
	book := brain.NewConversationBook(store, options, quiet)
	book.ShowPicturesFrom(shelf)
	summarizer := braintest.NewModel(t, braintest.Say("主人发过两张猫的照片。"))
	book.SummarizeWith(brain.Agent{Name: "摘要", Model: summarizer})
	model := braintest.NewModel(t)
	say := func(input brain.TextInput, contextTokens int) {
		t.Helper()
		reply := braintest.Say("好。")
		reply.Usage = &brain.ReplyUsage{PromptTokens: contextTokens, OutputTokens: 5}
		input.Person, input.Language = "主人", "zh"
		textInput(t, newTextSession(t, book, model.Then(reply), "t1", nil, nil), input)
	}
	say(brain.TextInput{Pictures: shelf.sent("a", "b")}, 100)
	say(brain.TextInput{Text: strings.Repeat("长", 30_000)}, 90_000) // 放不下了：第一轮移出窗口
	waitFor(t, func() bool { record, _, _ := store.LoadConversation("主人", "t1"); return record.Summary != "" })
	if asked := summarizer.LastRequest().Last().Text; !strings.Contains(asked, "主人：（只发了 2 张图，没有写字）") {
		t.Errorf("交给摘要的：%s", asked)
	}
	say(brain.TextInput{Text: "在吗"}, 100)
	if got := picturesIn(model.LastRequest()); len(got) != 0 || !strings.Contains(model.LastRequest().System(), "两张猫的照片") {
		t.Errorf("压进摘要以后还带着图：%v", got)
	}
}

// 估上下文多长时图也算：按宽高一块 28 × 28；不知道宽高的按存得下的最大一张。
func TestEstimatedTokensCountPictures(t *testing.T) {
	store, shelf := openTestConversations(t), pictureShelf{}
	book := pictureBook(t, store, shelf)
	estimate := func(messages ...brain.ChatMessage) int {
		total := 0
		for _, message := range messages {
			total += brain.EstimateMessageTokens(message)
		}
		return total
	}
	plain := estimate(brain.ChatMessage{Role: brain.RoleUser, Text: "看"})
	cases := map[string]int{
		`{"role":"user","text":"看","attachments":[{"id":"a","width":1568,"height":1176}],"attachment":"a"}`:                             56 * 42,
		`{"role":"user","text":"看","attachments":[{"id":"a","width":29,"height":28},{"id":"b","width":1,"height":1}],"attachment":"a"}`: 2 + 1,
		`{"role":"user","text":"看","attachment":"a"}`:                                                                                   56 * 56,
	}
	for _, data := range slices.Sorted(maps.Keys(cases)) {
		var message brain.ChatMessage
		if err := json.Unmarshal([]byte(data), &message); err != nil {
			t.Fatal(err)
		}
		if got := estimate(message) - plain; got != cases[data] {
			t.Errorf("%s：图算了 %d，应为 %d", data, got, cases[data])
		}
	}
	model := braintest.NewModel(t, braintest.Say("好。"))
	textInput(t, newTextSession(t, book, model, "t1", nil, nil), brain.TextInput{Text: "看", Person: "主人", Pictures: shelf.sent("a", "b")})
	if tokens, err := book.EstimatedContext("主人", "t1"); err != nil || tokens < 2*56*42 || tokens > 2*56*42+100 {
		t.Errorf("换档之前的估算要算上两张图（各 %d）：%d %v", 56*42, tokens, err)
	}
}
