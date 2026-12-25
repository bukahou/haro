package outgoingmail

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/catchup"
	"github.com/bukahou/haro/internal/fieldissue"
)

// Options 是部件。
type Options struct {
	Mailer   Mailer
	AskedTTL time.Duration  // 当面说的多久没点就作废；零值 = AskedTTL
	Location *time.Location // 「今天」按哪个时区；nil = time.Local
	Now      func() time.Time
	Logger   *slog.Logger
}

// Service 见包的说明。可以并发使用。
type Service struct {
	Options
	store       *Store
	proofreader Proofreader // 见 ProofreadWith；nil = 不核对

	mu      sync.Mutex
	sending map[string]chan struct{} // 正在发的：发完关掉
	work    sync.WaitGroup
	closed  bool
}

const (
	// sendTimeout 是发一封最多等多久：等不到就记成不知道发出去没有。定值
	sendTimeout = 45 * time.Second
	// lookupTimeout 是起草时查以前有没有给他们发过信，一共最多等多久；查不出来的当成第一次。定值
	lookupTimeout = 8 * time.Second
	// recordAttempts、recordDelay：发完记不下结果（库一时写不了）时再试几次、隔多久。定值
	recordAttempts = 5
	recordDelay    = 300 * time.Millisecond
	// knownMails：拿发过的多少封里的收件人来认熟人。定值
	knownMails = 500
	// purgeEvery：多久清一次；tombstoneFor：删掉的记录剩下的那一行留多久（数一天发了几封用）。定值
	purgeEvery   = 24 * time.Hour
	tombstoneFor = 48 * time.Hour
)

// NewService 建好；上次停的时候发到一半的，记成不知道发出去没有。
func NewService(ctx context.Context, store *Store, options Options) *Service {
	options.AskedTTL = cmp.Or(options.AskedTTL, AskedTTL)
	options.Location = cmp.Or(options.Location, time.Local)
	if options.Now == nil {
		options.Now = time.Now
	}
	options.Logger = options.Logger.With("component", "outgoingmail")
	s := &Service{Options: options, store: store, sending: map[string]chan struct{}{}}
	started := s.now()
	catchup.Do(ctx, s.Logger, "上次停的时候发到一半的邮件，记成不知道发出去没有", func(ctx context.Context) error { // 没记下的照样不会重发，App 里也写不知道（见 settled）
		abandoned, err := store.abandonSending(ctx, started, s.now())
		if abandoned > 0 {
			s.Logger.Warn("上次停的时候有邮件发到一半：不知道发出去没有，不自己重发", "mails", abandoned)
		}
		return err
	})
	return s
}

func (s *Service) now() time.Time { return s.Now().UTC().Truncate(time.Second) }

// Run 定时清掉没发出去、放了很久的，随 ctx 结束。
func (s *Service) Run(ctx context.Context) {
	for {
		now := s.now()
		if purged, err := s.store.purge(ctx, now.Add(-KeepUnsent), now.Add(-tombstoneFor)); err != nil && ctx.Err() == nil {
			s.Logger.Warn("清没发出去的邮件出错（下次再清）", "err", err)
		} else if purged > 0 {
			s.Logger.Info("清掉放了很久没发的邮件", "mails", purged)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(purgeEvery):
		}
	}
}

// Close 等正在发的发完（最多一封的时限），再关库。
func (s *Service) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.work.Wait()
	return s.store.Close()
}

// ErasePerson 删掉这个人的全部（彻底删账号时用）。
func (s *Service) ErasePerson(ctx context.Context, person string) error {
	return s.store.ErasePerson(ctx, person)
}

// Ready 判断现在能不能替他发（见 Mailer.Ready）。
func (s *Service) Ready(ctx context.Context, person string) error {
	return s.Mailer.Ready(ctx, person)
}

// Evidence 说得出模型写的东西哪些是主人自己说过的：在起草的那条对话里看。主人自己动手改的用不着（nil）。
type Evidence interface {
	// Wrote 判断主人自己写过这个地址；Mentioned 判断这条对话里（包括查到的邮件、网页里）出现过没有
	Wrote(address string) bool
	Mentioned(address string) bool
	// NewLinks 是一段话里主人没写过的网址
	NewLinks(text string) []string
	// Talk 是主人和 haro 在这条对话里说的话，早的在前（太长时只有最近的）
	Talk() []Line
}

// Request 是起草一封。
type Request struct {
	Thread     string
	Origin     Origin
	To, Cc     []Address
	Subject    string // 回信时要空着：照原信
	Body       string
	ReplyTo    *ReplyTo // nil = 新写一封
	SawOutside bool
	Evidence   Evidence
}

// ReplyTo 是回哪一封。
type ReplyTo struct{ ThreadID, MessageID string }

// Draft 起草一封，等主人在 App 里点。
func (s *Service) Draft(ctx context.Context, person string, request Request) (Mail, error) {
	if err := s.Mailer.Ready(ctx, person); err != nil {
		return Mail{}, err
	}
	content := Content{To: request.To, Cc: request.Cc, Subject: request.Subject, Body: request.Body}
	var reply *Reply
	if request.ReplyTo != nil {
		if strings.TrimSpace(request.Subject) != "" {
			return Mail{}, ErrReplySubject
		}
		original, err := s.Mailer.Original(ctx, person, request.ReplyTo.ThreadID, request.ReplyTo.MessageID)
		if err != nil {
			return Mail{}, err
		}
		if original.From != nil {
			original.From = new(original.From.shown())
		}
		reply, content.Subject = &original, replySubject(original.Subject)
		if len(content.To) == 0 {
			content.To = original.To
		}
	}
	w, err := s.write(ctx, person, AuthorHaro, content, reply, request.Evidence, nil)
	if err != nil {
		return Mail{}, err
	}
	now := s.now()
	mail := Mail{ID: rand.Text(), Person: person, Thread: request.Thread, Origin: cmp.Or(request.Origin, OriginAsked), Reply: reply, SawOutside: request.SawOutside, ProposedAt: now}
	mail.ExpiresAt = now.Add(s.ttl(mail.Origin))
	if err := s.store.insert(ctx, mail, w); err != nil {
		return Mail{}, err
	}
	s.Logger.Info("起草了一封邮件，等主人在 App 里点", "mail", mail.ID, "person", person, "recipients", len(w.content.Recipients()), "reply", reply != nil, "expires", mail.ExpiresAt)
	return s.Find(ctx, person, mail.ID, 0)
}

func (s *Service) ttl(origin Origin) time.Duration {
	if origin == OriginPrepared {
		return PreparedTTL
	}
	return s.AskedTTL
}

// replySubject 是回信的主题：原信的前面加 Re:，已经有的不再加。
func replySubject(subject string) string {
	subject = strings.Join(strings.Fields(subject), " ")
	if len(subject) >= 3 && strings.EqualFold(subject[:3], "re:") {
		return subject
	}
	return strings.TrimSpace("Re: " + brief(subject, MaxSubjectRunes-4))
}

func brief(text string, limit int) string {
	if runes := []rune(text); len(runes) > limit {
		return string(runes[:limit])
	}
	return text
}

// Change 是只改其中几项；nil = 不动。
type Change struct {
	To, Cc        *[]Address
	Subject, Body *string
}

// Revise 是主人说「语气客气点」「加一句」：haro 出新的一版，旧的作废。改的是最新的那一版。
func (s *Service) Revise(ctx context.Context, person, id string, change Change, sawOutside bool, evidence Evidence) (Mail, error) {
	return s.revise(ctx, person, id, 0, AuthorHaro, change, sawOutside, evidence)
}

// Edit 是主人在 App 里直接改字：出新的一版，旧的作废。version 是他看着的那一版：不是最新的了时 ErrChanged。
func (s *Service) Edit(ctx context.Context, person, id string, version int, change Change) (Mail, error) {
	return s.revise(ctx, person, id, max(version, 1), AuthorOwner, change, false, nil)
}

func (s *Service) revise(ctx context.Context, person, id string, version int, author Author, change Change, sawOutside bool, evidence Evidence) (Mail, error) {
	current, err := s.Find(ctx, person, id, 0)
	switch {
	case err != nil:
		return Mail{}, err
	case version > 0 && version != current.Version:
		return current, ErrChanged
	case !current.CanChange():
		return current, ErrClosed
	case author == AuthorHaro && current.Reply != nil && change.Subject != nil && *change.Subject != current.Content.Subject:
		return current, ErrReplySubject
	}
	content := current.Content
	if change.To != nil {
		content.To = *change.To
	}
	if change.Cc != nil {
		content.Cc = *change.Cc
	}
	content.Subject, content.Body = deref(change.Subject, content.Subject), deref(change.Body, content.Body)
	if author == AuthorHaro { // 上一版里就有的，不算新找来的
		evidence = carried{Evidence: evidence, mail: current}
	}
	w, err := s.write(ctx, person, author, content, current.Reply, evidence, &current)
	if err != nil {
		return current, err
	}
	if author == AuthorOwner {
		w.notes.Links = slices.DeleteFunc(slices.Clone(current.Notes.Links), func(link string) bool { return !strings.Contains(w.content.Body, link) })
		for i, note := range w.notes.Recipients { // 上一版标着「从别处找来的」，他没动的照样标着
			if slices.Contains(current.Notes.Of(Address{Address: note.Address}).Marks, MarkFromOutside) {
				w.notes.Recipients[i].Marks = append(note.Marks, MarkFromOutside)
			}
		}
	}
	now := s.now()
	revised, err := s.store.revise(ctx, person, id, current.Version, w, sawOutside, now, now.Add(s.ttl(current.Origin)))
	if err != nil {
		return current, err
	}
	latest, err := s.Find(ctx, person, id, 0)
	if err != nil {
		return Mail{}, err
	}
	if !revised { // 刚在别处改过、点了发送
		if latest.Version != current.Version {
			return latest, ErrChanged
		}
		return latest, ErrClosed
	}
	s.Logger.Info("邮件出了新的一版，旧的作废", "mail", id, "person", person, "version", latest.Version, "author", author)
	return latest, nil
}

func deref(value *string, otherwise string) string {
	if value == nil {
		return otherwise
	}
	return *value
}

// carried 是改一版时的依据：上一版里就有的地址、网址，照上一版的标记算。
type carried struct {
	Evidence
	mail Mail
}

func (c carried) Wrote(address string) bool {
	one := Address{Address: address}
	return contains(c.mail.Content.Recipients(), one) && !slices.Contains(c.mail.Notes.Of(one).Marks, MarkFromOutside) || c.Evidence.Wrote(address)
}

func (c carried) Mentioned(address string) bool {
	return contains(c.mail.Content.Recipients(), Address{Address: address}) || c.Evidence.Mentioned(address)
}

func (c carried) NewLinks(text string) []string {
	return slices.DeleteFunc(c.Evidence.NewLinks(text), func(link string) bool {
		return strings.Contains(c.mail.Content.Body, link) && !slices.Contains(c.mail.Notes.Links, link)
	})
}

// write 核对、整理要存的一版，算好要给主人标出来的；previous 是改的哪一版（nil = 新起草的）。
func (s *Service) write(ctx context.Context, person string, author Author, content Content, reply *Reply, evidence Evidence, previous *Mail) (written, error) {
	content, err := normalized(content)
	if err != nil {
		return written{}, err
	}
	known, err := s.store.recipients(ctx, person, knownMails)
	if err != nil {
		return written{}, err
	}
	var original []Address
	if reply != nil {
		original = append(slices.Clone(reply.To), reply.Others...)
	}
	for _, address := range content.Recipients() {
		if evidence != nil && !contains(original, address) && !contains(known, address) && !evidence.Mentioned(address.Address) {
			return written{}, fieldissue.InBody(ErrUnknownAddress, "unknown_address", nil, address.Address+" 哪里都没出现过：不要猜，问主人地址是什么", "to")
		}
	}
	notes := Notes{}
	var reviewing sync.WaitGroup
	reviewing.Go(func() { notes.Review = s.proofread(ctx, person, author, content, reply, evidence, previous) }) // 和查以前发没发过同时做
	defer reviewing.Wait()
	looking, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	for _, address := range content.Recipients() {
		note := RecipientNote{Address: address.Address}
		inOriginal, sentBefore := contains(original, address), contains(known, address)
		if like, found := looksLike(address, original, true); found {
			note.Marks, note.Like = append(note.Marks, MarkLooksLike), like.Address
		} else if like, found := looksLike(address, known, false); found && !sentBefore {
			note.Marks, note.Like = append(note.Marks, MarkLooksLike), like.Address
		}
		if reply != nil && !inOriginal {
			note.Marks = append(note.Marks, MarkNotInOriginal)
		}
		if !sentBefore && !s.sentTo(looking, person, address) {
			note.Marks = append(note.Marks, MarkFirstTime)
		}
		if evidence != nil && !inOriginal && !sentBefore && !evidence.Wrote(address.Address) {
			note.Marks = append(note.Marks, MarkFromOutside)
		}
		if len(note.Marks) > 0 {
			notes.Recipients = append(notes.Recipients, note)
		}
	}
	if reply != nil {
		for _, address := range reply.To {
			if !contains(content.Recipients(), address) {
				notes.LeftOut = append(notes.LeftOut, address)
			}
		}
	}
	if evidence != nil {
		notes.Links = evidence.NewLinks(content.Subject + "\n" + content.Body)
	}
	reviewing.Wait()
	return written{author: author, content: content, notes: notes}, nil
}

// sentTo 判断邮箱里有没有给这个地址发过的信；查不出来的当成没有（多标一次不要紧）。
func (s *Service) sentTo(ctx context.Context, person string, address Address) bool {
	before, err := s.Mailer.SentTo(ctx, person, address.Address)
	if err != nil {
		s.Logger.Info("没查出来以前有没有给他发过信：当成第一次", "person", person, "kind", errorKind(err))
	}
	return err == nil && before
}

// errorKind 是错误写进日志的样子：只写种类。对方的原话里可能带着地址、信里的话，日志不是只有主人看得到。
func errorKind(err error) string {
	var kinds []string
	for ; err != nil && len(kinds) < maxErrorKinds; err = errors.Unwrap(err) {
		if kind := fmt.Sprintf("%T", err); len(kinds) == 0 || kinds[len(kinds)-1] != kind {
			kinds = append(kinds, kind)
		}
	}
	return strings.Join(kinds, " ← ")
}

// maxErrorKinds：一个错误最多写几层。定值
const maxErrorKinds = 5

// normalized 核对、整理一版的内容。
func normalized(content Content) (Content, error) {
	invalid := func(rule, message string, values map[string]string, pointer ...string) (Content, error) {
		return Content{}, fieldissue.InBody(ErrInvalid, rule, values, message, pointer...)
	}
	limit := func(n int) map[string]string { return map[string]string{"limit": strconv.Itoa(n)} }
	var seen []Address
	for _, field := range []struct {
		name string
		list *[]Address
	}{{"to", &content.To}, {"cc", &content.Cc}} {
		var kept []Address
		for i, address := range *field.list {
			clean, ok := address.normalized()
			if !ok {
				return invalid("email", "要写完整的邮箱地址：收件人只知道名字的，先从邮件里找，找到的列给主人选", nil, field.name, strconv.Itoa(i), "address")
			}
			if !contains(seen, clean) {
				seen, kept = append(seen, clean), append(kept, clean)
			}
		}
		*field.list = kept
	}
	content.Subject, content.Body = strings.Join(strings.Fields(visible(content.Subject)), " "), strings.TrimSpace(visible(content.Body))
	switch {
	case len(content.To) == 0:
		return invalid("required", "要写收件人", nil, "to")
	case len(seen) > MaxRecipients:
		return invalid("maxItems", "收件人和抄送太多", limit(MaxRecipients), "to")
	case content.Subject == "":
		return invalid("required", "要写主题", nil, "subject")
	case utf8.RuneCountInString(content.Subject) > MaxSubjectRunes:
		return invalid("maxLength", "主题太长", limit(MaxSubjectRunes), "subject")
	case content.Body == "":
		return invalid("required", "要写正文", nil, "body")
	case utf8.RuneCountInString(content.Body) > MaxBodyRunes:
		return invalid("maxLength", "正文太长", limit(MaxBodyRunes), "body")
	}
	return content, nil
}

// Find 取一封的第 version 版（0 = 最新的）；没有时 ErrNotFound。
func (s *Service) Find(ctx context.Context, person, id string, version int) (Mail, error) {
	mail, err := find(ctx, s.store.db, person, id, version)
	return s.settled(mail), err
}

// WrittenIn 判断有没有哪一封（过期了、发过了的也算）是在 thread 这条对话里起草的。
func (s *Service) WrittenIn(ctx context.Context, person, thread string) (bool, error) {
	return s.store.writtenIn(ctx, person, thread)
}

// Carried 是对话里的一张卡片现在该显示哪一版：haro 写的第 version 版；主人后来自己改了字、又拿出来看过（Retry）、haro 还没再改过的，是最后那一版。
func (s *Service) Carried(ctx context.Context, person, id string, version int) (Mail, error) {
	mail, err := s.Find(ctx, person, id, version)
	for err == nil && mail.Superseded() {
		var next Mail
		if next, err = s.Find(ctx, person, id, mail.Version+1); err != nil || next.Author != AuthorOwner && digestOf(next.Content, next.Reply) != digestOf(mail.Content, mail.Reply) {
			break
		}
		mail = next
	}
	return mail, err
}

// SentFolder 是在邮箱里看「已发送」的网址。
func (s *Service) SentFolder() string { return s.Mailer.SentFolder() }

// settled 是现在的样子：过期了的写成过期，说是正在发、其实没人在发的写成不知道。
func (s *Service) settled(mail Mail) Mail {
	mail.State = mail.stateAt(s.now())
	if mail.State == StateSending {
		s.mu.Lock()
		_, inFlight := s.sending[mail.ID]
		s.mu.Unlock()
		if !inFlight {
			mail.State = StateUnknown
		}
	}
	return mail
}

func (s *Service) settledAll(list []Mail, err error) ([]Mail, error) {
	for i := range list {
		list[i] = s.settled(list[i])
	}
	return list, err
}

// Waiting 是还在等他点的，先作废的在前。
func (s *Service) Waiting(ctx context.Context, person string) ([]Mail, error) {
	return s.settledAll(s.store.open(ctx, person, s.now()))
}

// Records 是发送记录：点过发送的，新的在前，最多 limit 封；before 是上一页最后一封。
func (s *Service) Records(ctx context.Context, person, before string, limit int) ([]Mail, error) {
	return s.settledAll(s.store.attempts(ctx, person, before, limit))
}

// Expired 是过期了没发的，刚过期的在前，最多 limit 封；放了 KeepUnsent 以后清掉。
func (s *Service) Expired(ctx context.Context, person string, limit int) ([]Mail, error) {
	return s.settledAll(s.store.expired(ctx, person, s.now(), limit))
}

// Retry 是「再拿出来看看」：过期了的、确定没发出去的重新等他点，⛔ 不直接发。出新的一版（内容一样）：先前点过发送、路上耽搁了才到的那一次，
// 看着的是旧的，不会就这么发出去。再点一次一样。
func (s *Service) Retry(ctx context.Context, person, id string, version int) (Mail, error) {
	return s.act(ctx, person, id, func(mail Mail, now time.Time) (bool, error) {
		return s.store.reopen(ctx, person, id, version, now, now.Add(s.ttl(mail.Origin)))
	}, func(mail Mail) error {
		switch mail.Version {
		case version:
			return ErrClosed
		case version + 1: // 已经拿出来了（断线重试）
			if before, err := s.Find(ctx, person, id, version); err == nil && mail.State == StateOpen && digestOf(before.Content, before.Reply) == digestOf(mail.Content, mail.Reply) {
				return nil
			}
		}
		return ErrChanged
	})
}

// Discard 是不要了；已经不要了的原样返回。
func (s *Service) Discard(ctx context.Context, person, id string) (Mail, error) {
	return s.act(ctx, person, id, func(_ Mail, now time.Time) (bool, error) { return s.store.cancel(ctx, person, id, now) }, func(mail Mail) error {
		if mail.State == StateCancelled {
			return nil
		}
		return ErrClosed
	})
}

// act 做一次、返回做完的样子；没做成的由 why 说明为什么。
func (s *Service) act(ctx context.Context, person, id string, do func(mail Mail, now time.Time) (bool, error), why func(mail Mail) error) (Mail, error) {
	mail, err := s.Find(ctx, person, id, 0)
	if err != nil {
		return Mail{}, err
	}
	done, err := do(mail, s.now())
	if err != nil {
		return mail, err
	}
	if mail, err = s.Find(ctx, person, id, 0); err != nil || done {
		return mail, err
	}
	return mail, why(mail)
}

// Remove 删掉一条记录（邮箱里的不动）；等着的、正在发的是 ErrClosed。
func (s *Service) Remove(ctx context.Context, person, id string) error {
	if _, err := s.Find(ctx, person, id, 0); err != nil {
		return err
	}
	removed, err := s.store.remove(ctx, person, id, s.now())
	if err == nil && !removed {
		return ErrClosed
	}
	return err
}

// Send 是主人在 App 里点了发送：version 是他看着的那一版。等到有结果才返回（ctx 结束了照样发完）；同一版再点一次不会再发，返回那一次的结果。
// 改过了的 ErrChanged，过期了的 ErrExpired，不要了的 ErrClosed，还留着空的 ErrBlanks，今天发得太多的 ErrDailyLimit：都没有发。
func (s *Service) Send(ctx context.Context, person, id string, version int) (Mail, error) {
	seen, err := s.Find(context.WithoutCancel(ctx), person, id, version) // 一版写好了就不再变：先看它留没留着空
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Mail{}, err
	}
	if seen.Waiting() && !seen.CanSend() {
		return seen, ErrBlanks
	}
	done, err := s.start(ctx, person, id, version)
	if err != nil {
		return Mail{}, err
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done(): // 他那边断了：照样发完，再看的时候有结果
		}
	}
	mail, err := s.Find(context.WithoutCancel(ctx), person, id, 0)
	switch {
	case err != nil:
		return Mail{}, err
	case mail.Version != version:
		return mail, ErrChanged
	}
	switch mail.State {
	case StateSending, StateSent, StateUnknown, StateFailed:
		return mail, nil
	case StateExpired:
		return mail, ErrExpired
	}
	return mail, ErrClosed
}

// start 换到「正在发」的那一处去发，返回什么时候发完；别处正在发的返回那一次的；没有在发的返回 nil。
func (s *Service) start(ctx context.Context, person, id string, version int) (<-chan struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if done, sending := s.sending[id]; sending {
		return done, nil
	}
	if s.closed {
		return nil, context.Canceled
	}
	now := s.now()
	local := now.In(s.Location)
	taken, err := s.store.take(context.WithoutCancel(ctx), person, id, version, now, time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, s.Location), DailyLimit)
	if err != nil || !taken {
		return nil, err
	}
	done := make(chan struct{})
	s.sending[id] = done
	s.work.Go(func() {
		defer func() {
			s.mu.Lock()
			delete(s.sending, id)
			s.mu.Unlock()
			close(done)
		}()
		s.deliver(person, id, version, now)
	})
	return done, nil
}

// deliver 真的去发换到的这一封，记下结果。不跟着点的那次请求走：他关了页面也照样有结果。
func (s *Service) deliver(person, id string, version int, now time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
	defer cancel()
	log := s.Logger.With("mail", id, "person", person, "version", version)
	state, reason, sent := StateSent, Reason(""), Sent{}
	mail, err := find(ctx, s.store.db, person, id, version)
	if err != nil { // 还没开始发
		err = &NotSentError{Reason: ReasonUnreachable, Err: err}
	} else {
		sent, err = s.Mailer.Send(ctx, Approve(person, id, version, mail.Content, mail.Reply, now, now.Add(sendTimeout)), mail.Content, mail.Reply)
	}
	var notSent *NotSentError
	switch {
	case err == nil:
		log.Info("邮件发出去了")
	case errors.As(err, &notSent):
		state, reason = StateFailed, notSent.Reason
		log.Warn("邮件没发出去", "reason", reason, "kind", errorKind(err))
	default:
		state = StateUnknown
		log.Warn("邮件不知道发出去没有：不自己重发", "kind", errorKind(err))
	}
	for attempt := range recordAttempts {
		if err = s.store.finish(context.Background(), id, state, reason, sent, s.now()); err == nil {
			return
		}
		log.Error("记不下邮件发得怎样", "state", state, "attempt", attempt+1, "err", err)
		time.Sleep(recordDelay)
	}
}
