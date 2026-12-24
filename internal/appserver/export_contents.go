package appserver

import (
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/chat"
	"github.com/bukahou/haro/internal/dataexport"
	"github.com/bukahou/haro/internal/expenses"
)

// 导出的内容：照这个账号的主人在 App 里看得到的写 —— 每一块都从 App 用的同一个接口方法取（同一个账号、同一套权限），所以 App 里看不到的（删了的、
// 别人的）这里也不会有，JSON 的写法就是契约里的写法。一次只取一页，写完再取下一页。

//go:embed export_page.html
var exportPageSource string

// exportPages 是压缩包里的网页：字全部由 html/template 转义（模型、网页、邮件写的字都可能带着网页代码），不引用外面的东西。
var exportPages = template.Must(template.New("").Parse(exportPageSource))

// 做到哪了（export.note.step.*）。
const (
	exportStepStart         = "start"
	exportStepConversations = "conversations"
	exportStepImages        = "images"
	exportStepRecords       = "records"
)

// conversationsPerIndex：目录页里最多列几条对话（再多的在 conversations 目录里都有）。定值
const conversationsPerIndex = 5000

// everyBlock 是对话里的卡片全都要。
var everyBlock = []string{"sources", "change", "change_todo", "change_watch", "change_fixed_cost", "receipt", "memory", "mail", "event_group", "outreach"}

// errGone：接口说没有了（404）：做的时候主人删掉了。
var errGone = errors.New("已经没有了")

// replied 取出接口方法回的那一种；回的是出错的（problemReply）时报错，没有了的能用 gone 认出来。
func replied[T any](reply any, err error) (T, error) {
	var none T
	if err != nil {
		return none, err
	}
	if got, ok := reply.(T); ok {
		return got, nil
	}
	if refused, ok := reply.(problemReply); ok {
		if refused.problem.Code == appapi.ErrorCodeNotFound {
			return none, fmt.Errorf("取 %T：%w", none, errGone)
		}
		return none, fmt.Errorf("取 %T：%d %s", none, refused.problem.Status, refused.problem.Code)
	}
	return none, fmt.Errorf("取 %T：回的是 %T", none, reply)
}

// contents 是写一份的过程。
type contents struct {
	s       *Server
	ctx     context.Context
	account accounts.Account
	archive *dataexport.Archive
	images  []string           // 对话里的图片
	files   []appapi.SentFile  // 对话里的文件
	index   []conversationLink // 目录页里的对话
}

type conversationLink struct{ File, Title, Mark, When string }

// WriteExport 实现 dataexport.Source。
func (s *Server) WriteExport(ctx context.Context, account accounts.Account, language string, archive *dataexport.Archive) error {
	ctx = brain.WithLanguage(context.WithValue(ctx, callerKey{}, &caller{language: language, account: account, checked: true}), language)
	c := &contents{s: s, ctx: ctx, account: account, archive: archive}
	for _, part := range []struct {
		step  string
		open  bool
		write func() error
	}{
		{exportStepConversations, s.opts.Chat != nil, c.conversations},
		{exportStepImages, s.opts.Chat != nil, c.attached},
		{exportStepRecords, s.opts.Calendar != nil, c.calendar},
		{exportStepRecords, s.opts.Todos != nil, c.todos},
		{exportStepRecords, s.opts.Expenses != nil, c.expenses},
		{exportStepRecords, s.opts.MemoryBook != nil, c.memory},
		{exportStepRecords, s.opts.Research != nil, c.research},
		{exportStepRecords, s.opts.Watches != nil, c.watches},
		{exportStepRecords, s.opts.Mail != nil, c.mails},
		{exportStepRecords, s.hearsServices(ctx), c.serviceAlerts},
		{exportStepRecords, true, c.settings},
		{exportStepRecords, true, c.contentsPage},
	} {
		if !part.open {
			continue
		}
		archive.Step(part.step)
		if err := part.write(); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (c *contents) say(key string, values map[string]string) string {
	return c.s.exportText(c.ctx, key, values)
}

func (c *contents) when(at *time.Time) string {
	if at == nil || at.IsZero() {
		return ""
	}
	return at.Local().Format("2006-01-02 15:04")
}

// --- 对话

type exportedTurn struct {
	appapi.Turn
	// PreviousAnswers 是换掉了的旧回答（App 里点「上一版」看得到）
	PreviousAnswers any `json:"previous_answers,omitempty"`
}

func (c *contents) conversations() error {
	list, err := replied[appapi.ListConversations200JSONResponse](c.s.ListConversations(c.ctx, appapi.ListConversationsRequestObject{}))
	if err != nil {
		return err
	}
	for i, conversation := range list {
		title := deref(conversation.Title)
		switch {
		case conversation.Kind == appapi.Voice:
			title = c.say("page.voice", nil)
		case title == "":
			title = c.say("page.untitled", nil)
		}
		link := conversationLink{File: fmt.Sprintf("%04d-%s", i+1, dataexport.FileName(conversation.ConversationId)), Title: title, When: c.when(conversation.UpdatedAt)}
		if conversation.Incognito {
			link.Mark = c.say("page.incognito", nil)
		}
		switch err := c.conversation(conversation, link); {
		case gone(err): // 目录里不写；写了一半的已经收好尾
			c.s.logger.Info("导出：做的时候他删掉了这条对话，不接着写", "conversation", conversation.ConversationId)
			continue
		case err != nil:
			return fmt.Errorf("对话 %s: %w", conversation.ConversationId, err)
		}
		if len(c.index) < conversationsPerIndex {
			c.index = append(c.index, link)
		}
	}
	return nil
}

// eachPage 从最早的一页起，一页一页取一条对话。
func (c *contents) eachPage(id string, visit func([]appapi.Turn) error) error {
	after := int64(0)
	for {
		page, err := replied[appapi.ListTurns200JSONResponse](c.s.ListTurns(c.ctx, appapi.ListTurnsRequestObject{ConversationId: id, Params: appapi.ListTurnsParams{After: &after, Blocks: &everyBlock}}))
		if err != nil {
			return err
		}
		if len(page.Turns) == 0 {
			return nil
		}
		if err := visit(page.Turns); err != nil {
			return err
		}
		if last := page.Turns[len(page.Turns)-1].Seq; last <= after || len(page.Turns) < pageSize {
			return nil
		} else {
			after = last
		}
	}
}

// conversation 写一条对话的 JSON 和网页（压缩包里同一时间只能写一个文件：取两遍，不攒在内存里）。
// 主人这时删掉了它：还没写的不写，写了一半的收好尾（JSON 解得开、网页写明为什么到这里为止），返回的错误 gone 认得出。
func (c *contents) conversation(conversation appapi.Conversation, link conversationLink) error {
	if _, err := c.s.opts.Chat.Thread(c.ctx, c.account.OwnerPerson, threadOf(conversation.ConversationId)); err != nil {
		return err
	}
	into, err := c.archive.Create("conversations/" + link.File + ".json")
	if err != nil {
		return err
	}
	header, err := json.Marshal(conversation)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(into, "{\n\"conversation\": %s,\n\"turns\": [", header); err != nil {
		return err
	}
	first := true
	err = c.eachPage(conversation.ConversationId, func(turns []appapi.Turn) error {
		for _, turn := range turns {
			// 按钮、能不能做这些只在 App 里有用
			turn.Regenerate, turn.ContinueWriting = nil, nil
			written := exportedTurn{Turn: turn}
			if deref(turn.Versions) > 0 {
				versions, err := replied[appapi.ListTurnVersions200JSONResponse](c.s.ListTurnVersions(c.ctx, appapi.ListTurnVersionsRequestObject{ConversationId: conversation.ConversationId, Seq: turn.Seq, Params: appapi.ListTurnVersionsParams{Blocks: &everyBlock}}))
				if err != nil {
					return err
				}
				written.PreviousAnswers = versions
			}
			if !first {
				if _, err := io.WriteString(into, ","); err != nil {
					return err
				}
			}
			first = false
			if _, err := io.WriteString(into, "\n"); err != nil {
				return err
			}
			if err := dataexport.WriteJSON(into, written); err != nil {
				return err
			}
			c.images = append(c.images, deref(turn.Attachments)...)
			c.files = append(c.files, deref(turn.Files)...)
		}
		return nil
	})
	if gone(err) {
		_, writing := io.WriteString(into, "],\n\"deleted_while_exporting\": true\n}\n")
		return cmp.Or(writing, err)
	}
	if err != nil {
		return err
	}
	if _, err := io.WriteString(into, "]\n}\n"); err != nil {
		return err
	}
	page, err := c.archive.Create("conversations/" + link.File + ".html")
	if err != nil {
		return err
	}
	if err := exportPages.ExecuteTemplate(page, "conversation", map[string]any{"Language": c.s.languageOf(c.ctx), "Title": link.Title, "Mark": link.Mark, "Back": c.say("page.back", nil)}); err != nil {
		return err
	}
	err = c.eachPage(conversation.ConversationId, func(turns []appapi.Turn) error {
		shown := make([]shownTurn, 0, len(turns))
		for _, turn := range turns {
			shown = append(shown, c.shownTurn(turn))
		}
		return exportPages.ExecuteTemplate(page, "turns", shown)
	})
	if gone(err) {
		return cmp.Or(exportPages.ExecuteTemplate(page, "foot", c.say("page.deleted", nil)), err)
	}
	if err != nil {
		return err
	}
	return exportPages.ExecuteTemplate(page, "foot", "")
}

type shownTurn struct {
	When, Mark, Said string
	Images, Files    []shownFile
	Reply            []shownReply
}

type shownFile struct{ Name, Path string }

type shownReply struct {
	Text string
	Card bool
}

func (c *contents) shownTurn(turn appapi.Turn) shownTurn {
	shown := shownTurn{When: c.when(turn.At), Said: deref(turn.Said)}
	if turn.Remembering != nil && !turn.Remembering.Remember {
		shown.Mark = c.say("page.not_remembered", nil)
	}
	for _, id := range deref(turn.Attachments) {
		shown.Images = append(shown.Images, shownFile{Path: "../" + imagePath(id)})
	}
	for _, file := range deref(turn.Files) {
		shown.Files = append(shown.Files, shownFile{Name: file.Name, Path: "../" + (&url.URL{Path: filePath(file)}).EscapedPath()})
	}
	for _, block := range turn.Reply {
		if text := deref(block.Text); block.Type == appapi.ReplyBlockTypeText {
			shown.Reply = append(shown.Reply, shownReply{Text: text})
		} else if text := cardText(block); text != "" {
			shown.Reply = append(shown.Reply, shownReply{Text: text, Card: true})
		}
	}
	return shown
}

// cardText 是一张卡片写成的几行字。
func cardText(block appapi.ReplyBlock) string {
	var lines []string
	add := func(parts ...string) {
		if line := strings.TrimSpace(strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" }), " · ")); line != "" {
			lines = append(lines, line)
		}
	}
	switch {
	case block.Change != nil:
		add(block.Change.Title, deref(block.Change.StateNote))
	case block.EventGroup != nil:
		add(block.EventGroup.Title)
		for _, change := range block.EventGroup.Items {
			add(change.Title, deref(change.StateNote))
		}
	case block.Confirmation != nil:
		add(block.Confirmation.Label, block.Confirmation.StateLabel)
	case block.Research != nil:
		add(block.Research.Question)
	case block.Receipt != nil && block.Receipt.Receipt != nil:
		add(block.Receipt.Receipt.Title)
	case block.Mail != nil:
		add(block.Mail.Subject, block.Mail.StateLabel)
	case block.Outreach != nil:
		add(block.Outreach.KindLabel)
	case block.Memory != nil:
		add(block.Memory.Title, block.Memory.Detail)
	case block.Sources != nil:
		add(deref(block.SourcesLabel))
		for _, source := range *block.Sources {
			add(source.Title, deref(source.Url))
		}
	default:
		add(deref(block.Label))
	}
	return strings.Join(lines, "\n")
}

func imagePath(id string) string { return "images/" + dataexport.FileName(id) + ".jpg" }

// sentFileExtensions 是两种文件该有的扩展名（第一个是名字不像时补在后面的）：收的时候看的是内容，不是名字，
// 名字是 .html 的点开会当网页跑。
var sentFileExtensions = map[string][]string{string(attachments.DocumentPDF): {".pdf"}, string(attachments.DocumentText): {".txt", ".md", ".csv"}}

func filePath(file appapi.SentFile) string {
	name := dataexport.FileName(file.Name)
	if name == "" {
		name = file.Kind
	}
	if known := sentFileExtensions[file.Kind]; len(known) > 0 && !slices.Contains(known, strings.ToLower(path.Ext(name))) {
		name += known[0]
	}
	return "files/" + dataexport.FileName(file.FileId) + "-" + name
}

// attached 放对话里的图片和文件；文件已经没了的跳过。
func (c *contents) attached() error {
	done := map[string]bool{}
	for _, id := range c.images {
		if done[id] {
			continue
		}
		done[id] = true
		data, err := c.s.opts.Chat.Image(c.ctx, c.account.OwnerPerson, id)
		if err := c.put(imagePath(id), data, err); err != nil {
			return err
		}
	}
	for _, sent := range c.files {
		if done[sent.FileId] {
			continue
		}
		done[sent.FileId] = true
		file, attachment, err := c.s.opts.Chat.File(c.ctx, c.account.OwnerPerson, sent.FileId)
		if gone(err) {
			c.s.logger.Warn("导出：文件已经没了，跳过", "file", sent.FileId)
			continue
		}
		if err != nil {
			return err
		}
		err = c.archive.Copy(filePath(sent), file, attachment.CreatedAt)
		if err = errors.Join(err, file.Close()); err != nil {
			return err
		}
	}
	return nil
}

// put 放一张图；没了的（readErr 是没有了）跳过。
func (c *contents) put(name string, data []byte, readErr error) error {
	if gone(readErr) {
		c.s.logger.Warn("导出：图片已经没了，跳过", "name", name)
		return nil
	}
	if readErr != nil {
		return readErr
	}
	return c.archive.Copy(name, bytes.NewReader(data), time.Now())
}

// --- 日程、要办的、账目

func (c *contents) calendar() error {
	events, err := c.s.opts.Calendar.All(c.ctx, c.account.OwnerPerson)
	if err != nil {
		return err
	}
	location := c.s.opts.Calendar.Location()
	if named, err := time.LoadLocation(c.s.opts.TimeZone); err == nil && c.s.opts.TimeZone != "" { // 本机的时区没有名字
		location = named
	}
	into, err := c.archive.Create("calendar.ics")
	if err != nil {
		return err
	}
	if err := calendar.WriteICS(into, events, location, time.Now()); err != nil {
		return err
	}
	list := make([]appapi.CalendarEvent, 0, len(events))
	for _, event := range events {
		list = append(list, eventOf(event))
	}
	return c.archive.JSON("calendar.json", map[string]any{"events": list})
}

func (c *contents) todos() error {
	open, err := replied[appapi.ListTodos200JSONResponse](c.s.ListTodos(c.ctx, appapi.ListTodosRequestObject{}))
	if err != nil {
		return err
	}
	done, state := []appapi.TodoGroup{}, appapi.ListTodosParamsStateDone
	for before := (*string)(nil); ; {
		page, err := replied[appapi.ListTodos200JSONResponse](c.s.ListTodos(c.ctx, appapi.ListTodosRequestObject{Params: appapi.ListTodosParams{State: &state, Before: before}}))
		if err != nil {
			return err
		}
		done = append(done, page.Groups...)
		if before = page.NextBefore; before == nil {
			break
		}
	}
	return c.archive.JSON("todos.json", map[string]any{"open": open.Groups, "done": done})
}

func (c *contents) expenses() error {
	person := c.account.OwnerPerson
	table, err := c.s.expenseTable(c.ctx, person, allExpenses)
	if err != nil {
		return err
	}
	into, err := c.archive.Create("expenses.csv")
	if err != nil {
		return err
	}
	if _, err := into.Write(table); err != nil {
		return err
	}
	list, err := c.s.opts.Expenses.Expenses(c.ctx, person, allExpenses)
	if err != nil {
		return err
	}
	namer, err := c.s.categoryNamer(c.ctx, person)
	if err != nil {
		return err
	}
	written := make([]appapi.Expense, 0, len(list))
	for _, expense := range list {
		written = append(written, namer.expense(expense))
	}
	out := map[string]any{"expenses": written}
	receipts, err := replied[appapi.ListReceipts200JSONResponse](c.s.ListReceipts(c.ctx, appapi.ListReceiptsRequestObject{}))
	if err != nil {
		return err
	}
	out["open_receipts"] = receipts
	if out["categories"], err = replied[appapi.ListExpenseCategories200JSONResponse](c.s.ListExpenseCategories(c.ctx, appapi.ListExpenseCategoriesRequestObject{})); err != nil {
		return err
	}
	if out["settings"], err = replied[appapi.GetExpenseSettings200JSONResponse](c.s.GetExpenseSettings(c.ctx, appapi.GetExpenseSettingsRequestObject{})); err != nil {
		return err
	}
	if c.s.opts.FixedCosts != nil {
		if out["fixed_costs"], err = replied[appapi.ListFixedCosts200JSONResponse](c.s.ListFixedCosts(c.ctx, appapi.ListFixedCostsRequestObject{})); err != nil {
			return err
		}
	}
	if err := c.archive.JSON("expenses.json", out); err != nil {
		return err
	}
	done := map[string]bool{}
	receipt := func(id string, read func() ([]byte, error)) error {
		if done[id] {
			return nil
		}
		done[id] = true
		data, err := read()
		return c.put("receipts/"+dataexport.FileName(id)+".jpg", data, err)
	}
	for _, expense := range written {
		for _, id := range expense.Images {
			if err := receipt(id, func() ([]byte, error) { return c.s.opts.Expenses.ExpenseImage(c.ctx, person, expense.ExpenseId, id) }); err != nil {
				return err
			}
		}
	}
	for _, open := range receipts {
		for _, id := range open.Images {
			if err := receipt(id, func() ([]byte, error) { return c.s.opts.Expenses.ReceiptImage(c.ctx, person, open.ReceiptId, id) }); err != nil {
				return err
			}
		}
	}
	return nil
}

// --- 别的

func (c *contents) memory() error {
	page, err := replied[appapi.GetMemory200JSONResponse](c.s.GetMemory(c.ctx, appapi.GetMemoryRequestObject{}))
	if err != nil {
		return err
	}
	return c.archive.JSON("memory.json", map[string]any{"groups": page.Groups, "auto": page.Auto}) // 去掉了的不导出；最近新记的都在各组里
}

// allResearch 是「全部」。
const allResearch = 1_000_000

func (c *contents) research() error {
	tasks, err := c.s.opts.Research.Tasks(c.ctx, c.account.OwnerPerson, allResearch)
	if err != nil {
		return err
	}
	list := make([]appapi.ResearchTask, 0, len(tasks))
	for _, task := range tasks {
		list = append(list, c.s.researchTaskOf(c.ctx, c.account, task))
	}
	return c.archive.JSON("research.json", map[string]any{"tasks": list})
}

func (c *contents) watches() error {
	list, err := replied[appapi.ListWatches200JSONResponse](c.s.ListWatches(c.ctx, appapi.ListWatchesRequestObject{}))
	if err != nil {
		return err
	}
	type watched struct {
		appapi.Watch
		Checks []appapi.WatchCheck `json:"checks"`
	}
	out := make([]watched, 0, len(list.Watches))
	for _, watch := range list.Watches {
		checks, err := c.watchChecks(watch.WatchId)
		if gone(err) { // 做的时候他删掉了
			continue
		}
		if err != nil {
			return err
		}
		out = append(out, watched{Watch: watch, Checks: checks})
	}
	return c.archive.JSON("watches.json", map[string]any{"watches": out})
}

func (c *contents) watchChecks(id int64) ([]appapi.WatchCheck, error) {
	checks := []appapi.WatchCheck{}
	for before := (*int64)(nil); ; {
		page, err := replied[appapi.ListWatchChecks200JSONResponse](c.s.ListWatchChecks(c.ctx, appapi.ListWatchChecksRequestObject{WatchId: id, Params: appapi.ListWatchChecksParams{Before: before}}))
		if err != nil {
			return nil, err
		}
		checks = append(checks, page.Checks...)
		if before = page.NextBefore; before == nil {
			return checks, nil
		}
	}
}

// mails 是发过的（没发成的也在，各写着结果）；没点发送的草稿另外放，标明没有发。
func (c *contents) mails() error {
	records := []appapi.Mail{}
	unsent := map[string]any{"note": c.say("mails.unsent", nil)}
	for before := (*string)(nil); ; {
		page, err := replied[appapi.ListMails200JSONResponse](c.s.ListMails(c.ctx, appapi.ListMailsRequestObject{Params: appapi.ListMailsParams{Before: before}}))
		if err != nil {
			return err
		}
		if before == nil { // 只有第一页有
			unsent["waiting"], unsent["expired"] = page.Waiting, page.Expired
		}
		records = append(records, page.Records...)
		if before = page.NextBefore; before == nil {
			break
		}
	}
	return c.archive.JSON("mails.json", map[string]any{"mails": records, "unsent": unsent})
}

// serviceAlerts 是集群里的服务说的事（只有管理员有）。
func (c *contents) serviceAlerts() error {
	list := []appapi.ServiceAlert{}
	for before := (*string)(nil); ; {
		page, err := replied[appapi.ListServiceAlerts200JSONResponse](c.s.ListServiceAlerts(c.ctx, appapi.ListServiceAlertsRequestObject{Params: appapi.ListServiceAlertsParams{Before: before}}))
		if err != nil {
			return err
		}
		list = append(list, page.Items...)
		if before = page.NextBefore; before == nil {
			break
		}
	}
	return c.archive.JSON("service-alerts.json", map[string]any{"alerts": list})
}

// settings 是账号的设置；连接器只写接了哪几个（App 里看得到的那些），没有授权。
func (c *contents) settings() error {
	out := map[string]any{}
	add := func(name string, value any, err error) error {
		out[name] = value
		return err
	}
	me, err := replied[appapi.GetMe200JSONResponse](c.s.GetMe(c.ctx, appapi.GetMeRequestObject{}))
	if err = add("account", me, err); err != nil {
		return err
	}
	month, err := replied[appapi.GetSpending200JSONResponse](c.s.GetSpending(c.ctx, appapi.GetSpendingRequestObject{}))
	if err = add("spending", month, err); err != nil {
		return err
	}
	if c.s.opts.Household != nil {
		home, err := replied[appapi.GetHome200JSONResponse](c.s.GetHome(c.ctx, appapi.GetHomeRequestObject{}))
		if err = add("home", home, err); err != nil {
			return err
		}
	}
	if c.s.opts.OutreachSettings != nil {
		reach, err := replied[appapi.GetOutreachSettings200JSONResponse](c.s.GetOutreachSettings(c.ctx, appapi.GetOutreachSettingsRequestObject{}))
		if err = add("outreach", reach, err); err != nil {
			return err
		}
	}
	if c.s.opts.Connectors != nil {
		services, err := replied[appapi.ListConnectors200JSONResponse](c.s.ListConnectors(c.ctx, appapi.ListConnectorsRequestObject{}))
		if err = add("connectors", services.Connectors, err); err != nil {
			return err
		}
	}
	return c.archive.JSON("settings.json", out)
}

// contentsPage 是目录：每个文件是什么、什么没有导出、每条对话。
func (c *contents) contentsPage() error {
	into, err := c.archive.Create("index.html")
	if err != nil {
		return err
	}
	now := time.Now()
	return exportPages.ExecuteTemplate(into, "index", map[string]any{
		"Language": c.s.languageOf(c.ctx), "Title": c.say("page.title", map[string]string{"name": confirmName(c.account)}),
		"Made": c.say("page.made", map[string]string{"at": c.when(&now)}), "Sections": c.s.exportSections(c.ctx),
		"Conversations": c.index, "ConversationsTitle": c.say("page.conversations", nil)})
}

// closedNames 是库打不开、现在读不出来的几块叫什么；都好好的是空的。
func (s *Server) closedNames(ctx context.Context) string {
	var names []string
	for _, feature := range s.opts.Unavailable {
		names = append(names, s.texts.say(s.languageOf(ctx), "export.feature."+string(feature), nil))
	}
	return strings.Join(names, "、")
}

// gone 判断是不是这一张、这一份已经没有了。
func gone(err error) bool {
	return errors.Is(err, errGone) || errors.Is(err, chat.ErrNotFound) || errors.Is(err, expenses.ErrNotFound) || errors.Is(err, fs.ErrNotExist)
}
