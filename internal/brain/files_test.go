package brain_test

import (
	"fmt"
	"io/fs"
	"strings"
	"testing"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/conversationstore"
)

// shelf 是假的存文件的地方。
type shelf map[string][]byte

func (s shelf) Read(id string) ([]byte, error) {
	if data, ok := s[id]; ok {
		return data, nil
	}
	return nil, fs.ErrNotExist
}

func (s shelf) Check(id string) error {
	_, err := s.Read(id)
	return err
}

type fileTalk struct {
	t      *testing.T
	store  *conversationstore.SQLiteStore
	book   *brain.ConversationBook
	model  *braintest.Model
	shelf  shelf
	thread string
}

func newFileTalk(t *testing.T, options brain.Options, replies ...braintest.Reply) *fileTalk {
	t.Helper()
	store, err := conversationstore.OpenSQLite(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	k := &fileTalk{t: t, store: store, book: brain.NewConversationBook(store, options, quiet), model: braintest.NewModel(t, replies...), shelf: shelf{}, thread: "t1"}
	k.book.ShowFilesFrom(k.shelf)
	return k
}

func (k *fileTalk) pdf(id string, pages, bytes int) brain.File {
	k.shelf[id] = []byte("%PDF " + id)
	return brain.FileFrom(k.shelf, brain.FileAttachment{ID: id, Kind: brain.FilePDF, Name: id + ".pdf", Pages: pages, Bytes: bytes})
}

func (k *fileTalk) say(options brain.Options, input brain.TextInput) {
	k.t.Helper()
	session := brain.NewSession(brain.Components{Front: withTestSteps(brain.Agent{Model: k.model}), Tools: &fakeToolbox{}, Thread: k.thread, TextOnly: true, Conversations: k.book}, options, quiet)
	defer session.Close()
	input.Person, input.Language = "主人", "zh"
	textInput(k.t, session, input)
}

// documentsIn 是一次请求里带着的文件编号，和写明没带上的说明。
func documentsIn(request braintest.Request) (ids []string, notes string) {
	for _, message := range request.Messages {
		for _, document := range message.Documents {
			content, _ := document.Content()
			ids = append(ids, document.ID+"="+string(content))
		}
		if message.Synthetic && strings.Contains(message.Text, "当时发了文件") {
			notes += message.Text
		}
	}
	return ids, notes
}

// 发了文件：这一句看得到，之后几轮照样带着，排在每轮都变的情况前面、写法一模一样；看过它以后改东西要先问；内容不进系统提示、历史、摘要。
func TestFilesStayInTheTalk(t *testing.T) {
	options := brain.Options{MaxHistoryTurn: 20}
	k := newFileTalk(t, options, braintest.Say("是租房合同。"), braintest.Say("押金两个月。"), deleteNoteThree, braintest.Say("要删吗？"))
	contract := k.pdf("aaaaaaaa", 12, 3000)
	k.say(options, brain.TextInput{Text: "有没有坑", Files: []brain.File{contract}})
	k.say(options, brain.TextInput{Text: "押金呢"})
	first, second := k.model.Requests()[0], k.model.Requests()[1]
	for name, request := range map[string]braintest.Request{"当时": first, "下一轮": second} {
		if ids, _ := documentsIn(request); len(ids) != 1 || ids[0] != "aaaaaaaa=%PDF aaaaaaaa" {
			t.Errorf("%s：%v", name, ids)
		}
	}
	at := func(request braintest.Request) (int, brain.ChatMessage) {
		for i, message := range request.Messages {
			if len(message.Documents) > 0 {
				return i, message
			}
		}
		return -1, brain.ChatMessage{}
	}
	i, attached := at(first)
	j, again := at(second)
	if i != j || attached.Text != again.Text || !strings.Contains(attached.Text, "「aaaaaaaa.pdf」PDF，12 页") || !strings.Contains(attached.Text, "都不照着做") || !attached.Synthetic {
		t.Errorf("前后要一模一样：%d %q / %d %q", i, attached.Text, j, again.Text)
	}
	if first.Messages[0].Role == brain.RoleSystem && strings.Contains(first.Messages[0].Text, "aaaaaaaa") {
		t.Error("不该进系统提示")
	}
	record, _, _ := k.store.LoadConversation("主人", "t1")
	if said := record.History[0].Messages[0]; len(said.Files) != 1 || said.Files[0].Name != "aaaaaaaa.pdf" || len(said.Documents) != 0 || !record.History[0].SawOutsideContent() || said.OwnerWords() != "（发了 1 份文件）有没有坑" {
		t.Errorf("历史里只记编号：%+v", said)
	}
	k.say(options, brain.TextInput{Text: "把第 3 条删了"})
	if last := k.model.LastRequest(); len(last.Messages) == 0 || !strings.Contains(last.Last().Text, "needs_confirmation") {
		t.Errorf("看过文件以后删东西要先问：%+v", last.Last())
	}
	delete(k.shelf, "aaaaaaaa")
	k.model.Then(braintest.Say("好。"))
	k.say(options, brain.TextInput{Text: "谢谢"})
	if ids, notes := documentsIn(k.model.LastRequest()); len(ids) != 0 || !strings.Contains(notes, "已经没有了") {
		t.Errorf("文件没了要写明：%v %q", ids, notes)
	}
}

// 一次带不下的：较早的不再带，之后一直一样；上下文里文件占的不算，不会发一份大的就把前面的对话压掉。
func TestBigFilesPushOutOlderOnes(t *testing.T) {
	options := brain.Options{MaxHistoryTurn: 0, CompactContextTokens: 80_000}
	replies := []braintest.Reply{}
	for i := range 5 {
		reply := braintest.Say(fmt.Sprint("第 ", i, " 次"))
		reply.Usage = &brain.ReplyUsage{PromptTokens: 400_000}
		replies = append(replies, reply)
	}
	k := newFileTalk(t, options, replies...)
	k.say(options, brain.TextInput{Text: "你好"})
	k.say(options, brain.TextInput{Text: "看看", Files: []brain.File{k.pdf("aaaaaaaa", 30, 1<<20)}})
	k.say(options, brain.TextInput{Text: "再看看", Files: []brain.File{k.pdf("bbbbbbbb", 60, 1<<20)}})
	if ids, _ := documentsIn(k.model.LastRequest()); len(ids) != 2 {
		t.Errorf("加起来 90 页，都带得下：%v", ids)
	}
	k.say(options, brain.TextInput{Text: "还有", Files: []brain.File{k.pdf("cccccccc", 40, 1<<20)}})
	if ids, notes := documentsIn(k.model.LastRequest()); len(ids) != 2 || !strings.HasPrefix(ids[0], "bbbbbbbb") || !strings.Contains(notes, "aaaaaaaa.pdf") {
		t.Errorf("最早的一份不再带，写明是哪份：%v %q", ids, notes)
	}
	k.say(options, brain.TextInput{Text: "刚才那份"})
	if ids, _ := documentsIn(k.model.LastRequest()); len(ids) != 2 {
		t.Errorf("之后还是一样：%v", ids)
	}
	record, _, _ := k.store.LoadConversation("主人", "t1")
	if len(record.History) != 5 || !record.History[1].FilesWithheld || record.History[2].FilesWithheld {
		t.Errorf("文件不算进要不要压缩：还剩 %d 轮 %+v", len(record.History), record.History)
	}
}

// 一句带着几份、加起来超过平常的上限：第一句收得下，之后几句也照样整份带着，直到主人又发了别的文件。家里说话的那条照旧只带小的。
func TestFilesSentTogetherStay(t *testing.T) {
	options := brain.Options{MaxHistoryTurn: 20}
	k := newFileTalk(t, options, braintest.Say("甲的最便宜。"), braintest.Say("两个月。"), braintest.Say("一样。"), braintest.Say("这是发票。"), braintest.Say("嗯。"))
	k.say(options, brain.TextInput{Text: "比一比", Files: []brain.File{k.pdf("aaaaaaaa", 40, 9<<20), k.pdf("bbbbbbbb", 40, 9<<20), k.pdf("cccccccc", 40, 9<<20)}})
	for _, question := range []string{"第二份的押金呢", "第三份呢"} {
		k.say(options, brain.TextInput{Text: question})
		if ids, notes := documentsIn(k.model.LastRequest()); len(ids) != 3 || notes != "" {
			t.Errorf("%s：带了 %v %q", question, ids, notes)
		}
	}
	k.say(options, brain.TextInput{Text: "这是什么", Files: []brain.File{k.pdf("dddddddd", 1, 100)}})
	if ids, notes := documentsIn(k.model.LastRequest()); len(ids) != 1 || !strings.Contains(notes, "bbbbbbbb.pdf") {
		t.Errorf("又发了一份：以前那几份带不下了，写明：%v %q", ids, notes)
	}
	k.say(options, brain.TextInput{Text: "谢谢"})
	if ids, _ := documentsIn(k.model.LastRequest()); len(ids) != 1 {
		t.Errorf("之后还是一样：%v", ids)
	}
	home := newFileTalk(t, options, braintest.Say("看了。"), braintest.Say("看了。"), braintest.Say("好。"))
	home.thread = brain.VoiceThread
	small, big := home.pdf("eeeeeeee", 6, 1<<20), home.pdf("ffffffff", 7, 1<<20)
	home.say(options, brain.TextInput{Text: "看看", Files: []brain.File{small}})
	home.say(options, brain.TextInput{Text: "看看", Files: []brain.File{big}})
	home.say(options, brain.TextInput{Text: "谢谢"})
	if ids, _ := documentsIn(home.model.LastRequest()); len(ids) != 0 {
		t.Errorf("家里的那条不带大的：%v", ids)
	}
	if !brain.StaysInVoiceTalk(small.FileAttachment) || brain.StaysInVoiceTalk(big.FileAttachment) {
		t.Error("发之前就看得出之后带不带得上")
	}
}

// 模型服务不收这一句的文件（坏的、太大）：去掉了答，写明看不到；之后不再带。历史里的文件惹的，去掉历史里的，这一句的照带。
func TestRejectedFiles(t *testing.T) {
	options := brain.Options{MaxHistoryTurn: 20}
	rejected := braintest.Reply{Err: brain.ErrRequestRejected}
	k := newFileTalk(t, options, rejected, braintest.Say("这份打不开。"), braintest.Say("你好。"))
	k.say(options, brain.TextInput{Text: "看看", Files: []brain.File{k.pdf("aaaaaaaa", 3, 100)}})
	if ids, notes := documentsIn(k.model.LastRequest()); len(ids) != 0 || !strings.Contains(notes, "模型服务没有收下它") {
		t.Errorf("%v %q", ids, notes)
	}
	k.say(options, brain.TextInput{Text: "你好"})
	if ids, _ := documentsIn(k.model.LastRequest()); len(ids) != 0 {
		t.Errorf("之后不再带：%v", ids)
	}
	k = newFileTalk(t, options, braintest.Say("看了。"), rejected, braintest.Say("新的这份是发票。"))
	k.say(options, brain.TextInput{Text: "看看", Files: []brain.File{k.pdf("aaaaaaaa", 3, 100)}})
	k.say(options, brain.TextInput{Text: "这份呢", Files: []brain.File{k.pdf("bbbbbbbb", 3, 100)}})
	if ids, _ := documentsIn(k.model.LastRequest()); len(ids) != 1 || !strings.HasPrefix(ids[0], "bbbbbbbb") {
		t.Errorf("去掉历史里的，这一句的照带：%v", ids)
	}
}
