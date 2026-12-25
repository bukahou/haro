package brain

// Residents 是这台终端所属账号的两个「人」（对话、记忆、提醒等存储按人存）：认出是本人的声音时用本人，
// 别的声音（登记过的别人）用访客 —— 一台终端只认它所属账号的本人。
// 零值 = 不分账号（管理员账号的终端、没带设备凭证的终端）：声纹认出的名字照用，还没认出时用全家共用（SharedPerson）。
type Residents struct {
	Owner      string // 账号本人
	Guest      string // 账号的访客
	OwnerVoice string // 本人的声纹名（声纹认出的说话人名字；accounts.VoiceprintNameOf）；空 = 同 Owner
	// OtherAccount 判断一个声纹名是不是别的账号的本人（accounts.IsAccountVoiceprint）：不分账号的终端上他们也算访客，
	// 不能替这家人确认危险的操作、提高上限，也看不到自己账号的东西。nil = 没有别的账号
	OtherAccount func(speaker string) bool
	// Forgotten 判断一个声纹名是不是已经注销的账号的本人：当成没登记过的声音，不管在哪台终端上。nil = 没有
	Forgotten func(speaker string) bool
}

// heard 是声纹报的名字在这里算谁：注销了的当成没认出来。
func (r Residents) heard(speaker string) string {
	if speaker != "" && r.Forgotten != nil && r.Forgotten(speaker) {
		return ""
	}
	return speaker
}

// VisitorPerson 是不分账号的终端上的访客（别的账号的人）：看不到这家人的资料和记忆，只给不碰这家人数据的工具
// （Components.VisitorTools）；说的话只留在内存里，这次醒着说完就忘 —— 存下来的话，下一个访客问得出来，本人又没有地方删。
const VisitorPerson = "_visitor"

// visitor 判断不分账号时，认出的这个声音是不是别的账号的人。
func (r Residents) visitor(speaker string) bool {
	return !r.separate() && r.OtherAccount != nil && r.OtherAccount(speaker)
}

// ownerVoice 是认出本人时声纹报的名字。
func (r Residents) ownerVoice() string {
	if r.OwnerVoice != "" {
		return r.OwnerVoice
	}
	return r.Owner
}

// separate 判断分不分账号。
func (r Residents) separate() bool { return r.Guest != "" }

// shared 是还没认出是谁时用的人：分账号时是访客，否则是全家共用。
func (r Residents) shared() string {
	if r.separate() {
		return r.Guest
	}
	return SharedPerson
}

// personFor 是声纹认出的名字在这台终端上算谁。
func (r Residents) personFor(speaker string) string {
	switch {
	case r.visitor(speaker):
		return VisitorPerson
	case !r.separate():
		return speaker
	case speaker == r.ownerVoice():
		return r.Owner
	}
	return r.Guest
}

// verified 判断这句的声纹算不算「声纹确认」（确认闸只让这样的人发起、确认会破坏的操作）：分账号时只有本人算；
// 不分账号时登记过的都算，别的账号的人除外。
func (r Residents) verified(speaker string) bool {
	return speaker != "" && !r.visitor(speaker) && (!r.separate() || speaker == r.ownerVoice())
}

// speakerLine 是告诉模型现在谁在说话的那一行；访客、全家共用时没有。verified 为 false：声纹没算出来，只是接着他的对话（speakerFor），不能说成认出了。
func (r Residents) speakerLine(person string, verified bool) string {
	switch {
	case person == "" || person == SharedPerson || person == VisitorPerson || (r.separate() && person == r.Guest):
		return ""
	case !verified:
		return "这一句没认出是谁说的（声纹没算出来），接的是" + r.ownerLabel(person) + "的对话：不一定是他本人，别叫他的名字。只跟主人本人说的内容没有给你，有人问起来，请本人来问。"
	case r.separate():
		return "现在说话的是这台终端的主人（按声纹认出）。"
	}
	return "现在说话的是：" + person + "（按声纹认出）。"
}

func (r Residents) ownerLabel(person string) string {
	if r.separate() {
		return "这台终端的主人"
	}
	return "「" + person + "」"
}

// reported 是告诉终端这句是谁说的：分账号时别人的名字换成访客；没认出（空）照旧是空。
func (r Residents) reported(speaker string) string {
	if speaker == "" {
		return ""
	}
	return r.personFor(speaker)
}
