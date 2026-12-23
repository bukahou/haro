package main

import (
	"context"
	"errors"
	"log/slog"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brainserver"
	"github.com/bukahou/haro/internal/realtimeproto"
)

// terminalAuthenticator 把账号库接到连接层：验终端握手带的设备凭证，记下它这次连进来的时间、版本、地址。
type terminalAuthenticator struct {
	store  *accounts.Store
	logger *slog.Logger
}

// Authenticate 实现 brainserver.Authenticator。账号停用、还在等同意时也当成凭证无效（终端提示重新配对）。
func (a terminalAuthenticator) Authenticate(ctx context.Context, credential, version, remote string) (brainserver.Identity, error) {
	terminal, account, err := a.store.AuthenticateTerminal(ctx, credential)
	switch {
	case errors.Is(err, accounts.ErrInvalidCredential), errors.Is(err, accounts.ErrDisabled), errors.Is(err, accounts.ErrPendingApproval):
		return brainserver.Identity{}, errors.Join(brainserver.ErrInvalidCredential, err)
	case err != nil:
		return brainserver.Identity{}, err
	}
	if err := a.store.TouchTerminal(ctx, terminal.ID, version, remote); err != nil {
		a.logger.Warn("记终端最近一次连进来失败（不影响连接）", "terminal", terminal.ID, "err", err)
	}
	return brainserver.Identity{TerminalID: terminal.ID, AccountID: account.ID, Owner: account.OwnerPerson, Guest: account.GuestPerson,
		Admin: account.Role == accounts.RoleAdmin}, nil
}

// terminalRegistrar 把账号库接到终端登记的接口（照 RFC 8628）。
type terminalRegistrar struct{ store *accounts.Store }

// StartRegistration 实现 brainserver.Registrar。
func (r terminalRegistrar) StartRegistration(ctx context.Context, name, version, remote, invite string) (realtimeproto.RegistrationStarted, error) {
	registration, err := r.store.StartRegistration(ctx, name, version, remote, invite)
	if errors.Is(err, accounts.ErrInviteInvalid) {
		return realtimeproto.RegistrationStarted{}, errors.Join(brainserver.ErrInviteInvalid, err)
	}
	if err != nil {
		return realtimeproto.RegistrationStarted{}, err
	}
	return realtimeproto.RegistrationStarted{Code: registration.Code, ShortID: registration.ShortID, PollToken: registration.PollToken,
		ExpiresIn: int(accounts.RegistrationTTL.Seconds()), Interval: int(accounts.RegistrationPollInterval.Seconds())}, nil
}

// PollRegistration 实现 brainserver.Registrar。
func (r terminalRegistrar) PollRegistration(ctx context.Context, pollToken string) (realtimeproto.RegistrationOutcome, error) {
	result, err := r.store.PollRegistration(ctx, pollToken)
	if errors.Is(err, accounts.ErrRegistrationNotFound) {
		return realtimeproto.RegistrationOutcome{}, brainserver.ErrRegistrationNotFound
	} else if err != nil {
		return realtimeproto.RegistrationOutcome{}, err
	}
	outcome := realtimeproto.RegistrationOutcome{TerminalID: result.TerminalID, Credential: result.Credential}
	switch result.Status {
	case accounts.RegistrationApproved:
		outcome.Status = realtimeproto.RegistrationApproved
	case accounts.RegistrationRejected:
		outcome.Status = realtimeproto.RegistrationRejected
	case accounts.RegistrationExpired:
		outcome.Status = realtimeproto.RegistrationExpired
	default:
		outcome.Status = realtimeproto.RegistrationPending
	}
	return outcome, nil
}

// terminalLookup 判断一个人的账号名下有没有终端（要办的催用）。管理员家的总算有：它的终端可以不带设备凭证，账号库里数不出来；
// 读不出来的也当成有（照常试）。没开 App 的接口时返回 nil：只有管理员一家。
func (a appAccounts) terminalLookup(ctx context.Context, logger *slog.Logger) func(person string) bool {
	if a.store == nil {
		return nil
	}
	return func(person string) bool {
		account := accounts.BillingAccountOf(person)
		if account == "" {
			return true
		}
		owned, err := a.store.TerminalsOf(ctx, account)
		if err != nil {
			logger.Warn("看账号名下有没有终端失败：当成有", "account", account, "err", err)
			return true
		}
		return len(owned) > 0
	}
}

// residentsOf 是这条连接的终端所属账号的两个人：管理员账号的终端、没带设备凭证的终端不分账号（声纹名照用，
// 别的账号的人算访客）。
func residentsOf(terminal brainserver.Terminal) brain.Residents {
	if terminal.Identity == nil || terminal.Identity.Admin {
		return brain.Residents{OtherAccount: accounts.IsAccountVoiceprint}
	}
	return brain.Residents{Owner: terminal.Identity.Owner, Guest: terminal.Identity.Guest,
		OwnerVoice: accounts.VoiceprintNameOf(terminal.Identity.Owner)}
}

// notPairedNotice 是没配对的终端被拒绝时放给人听的那一句：终端断着没有语音合成，由服务端合成一次。不知道对着的人说什么语言，用默认的。
func notPairedNotice(phrases brain.Phrases, synthesizer brain.SpeechSynthesizer, logger *slog.Logger) *brainserver.SpokenNotice {
	speak := func(ctx context.Context, text string) (realtimeproto.PCMAudio, error) {
		var whole realtimeproto.PCMAudio
		for audio, err := range synthesizer.Synthesize(ctx, brain.Utterance{Text: text, Emotion: brain.EmotionDefault}) {
			if err != nil {
				return realtimeproto.PCMAudio{}, err
			}
			whole.Format, whole.Data = audio.Format, append(whole.Data, audio.Data...)
		}
		if len(whole.Data) == 0 {
			return whole, errors.New("语音合成没有给出声音")
		}
		return whole, nil
	}
	return brainserver.NewSpokenNotice(phrases.Say("", brain.PhraseTerminalNotPaired, nil), speak, logger)
}
