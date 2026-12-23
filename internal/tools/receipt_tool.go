package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/expenses"
)

// FileReceiptTool 是把主人在对话里发的小票交给记账的工具（名字只在这里定义一处）。是不是小票、哪几张是同一笔，由模型看图判断。
const FileReceiptTool = "file_receipt"

// ConversationPictures 按编号取这个人在对话里发的图（整理好的 JPEG 和照片自带的拍摄时间），按顺序。没有了的返回 ErrPictureGone。
type ConversationPictures func(ctx context.Context, person string, ids []string) ([]attachments.Picture, error)

// ErrPictureGone 是对话里的图片已经没有了。
var ErrPictureGone = errors.New("这张图已经没有了：请主人重新发")

type fileReceiptInput struct {
	Images   []string `json:"images" jsonschema:"同一笔消费的单据是哪几张图：写图后面标着的编号，按顺序"`
	Category string   `json:"category,omitempty" jsonschema:"主人说了算哪一类时才填（分类的键）；没说不填，读的时候会选"`
	Note     string   `json:"note,omitempty" jsonschema:"主人要一起记下的话（例如「和小李吃的」「要报销」）；没说不填，不要写你从图里读到的"`
}

type fileReceiptOutput struct {
	ReceiptID string `json:"receipt_id"`
	Status    string `json:"status"`
	// HandedInBefore：同样的几张图以前交过，这次没有另记
	HandedInBefore bool   `json:"handed_in_before,omitempty"`
	Meaning        string `json:"meaning"`
}

// receiptMeanings 是小票的状态说给模型听的意思。
var receiptMeanings = map[string]string{
	expenses.StatusParsing:   "在后台读：读得清楚、对得上账的读完直接记进账本，别的等主人在 App 里核对。读好了不会再另外说，主人在 App 里看得到",
	expenses.StatusReady:     "已经读好了，等主人在 App 里核对后入账",
	expenses.StatusFailed:    "没读成",
	expenses.StatusConfirmed: "已经记进账本了，没有再记一笔",
}

func (d expenseDesk) addReceiptTool(server *mcp.Server, categories string) {
	AddTool(server, &mcp.Tool{Name: FileReceiptTool, Annotations: Changes,
		Description: "把主人发的图里的小票、发票、收据、订单页交给记账去读，记进账本。主人发来这类图时用（只发了图、没说话的也是），问的是别的（例如「这是什么店」）就不用；" +
			"不是单据的照片不用。一次交一笔：同一张长小票分几段拍的、小票和它的刷卡单放在同一次；几张不同的小票分几次交，每次交一笔的。" +
			"在后台读，不用等结果；你自己看到的金额不要再用 " + AddExpenseTool + " 记一遍。交完用一句话说收下了、在读，不要报你从图里读到的数。分类的键：" + categories + "。"},
		d.fileReceipt)
}

// fileReceipt 交一笔小票。图按这次请求里模型看得到的编号认，只能是这个人在这条对话里发的。
func (d expenseDesk) fileReceipt(ctx context.Context, in fileReceiptInput) (fileReceiptOutput, error) {
	person := brain.SpeakerFrom(ctx)
	if len(in.Images) == 0 || len(in.Images) > expenses.MaxImages {
		return fileReceiptOutput{}, brain.InvalidArguments(fmt.Errorf("一笔要 1 到 %d 张图", expenses.MaxImages))
	}
	var ids []string
	seen := map[string]bool{}
	for _, number := range in.Images {
		picture, ok := brain.ShownPicture(ctx, strings.TrimSpace(number))
		if !ok {
			return fileReceiptOutput{}, brain.InvalidArguments(fmt.Errorf("没有编号是 %q 的图：用图后面标着的编号", number))
		}
		if !seen[picture.ID] {
			seen[picture.ID], ids = true, append(ids, picture.ID)
		}
	}
	pictures, err := d.pictures(ctx, person, ids)
	if errors.Is(err, ErrPictureGone) {
		return fileReceiptOutput{}, brain.InvalidArguments(err)
	}
	if err != nil {
		return fileReceiptOutput{}, err
	}
	receipt, again, err := d.book.File(ctx, person, pictures, expenses.Hint{Category: strings.TrimSpace(in.Category), Note: in.Note, Language: brain.LanguageFrom(ctx)})
	d.logger.Info("对话里交小票", "receipt", receipt.ID, "images", len(ids), "again", again, "err", err)
	if errors.Is(err, expenses.ErrInvalid) || errors.Is(err, expenses.ErrTooMany) {
		return fileReceiptOutput{}, brain.InvalidArguments(err)
	}
	if err != nil {
		return fileReceiptOutput{}, err
	}
	brain.ShowCard(ctx, brain.Card{Kind: brain.CardReceipt, ReceiptID: receipt.ID, Again: again})
	return fileReceiptOutput{ReceiptID: receipt.ID, Status: receipt.Status, HandedInBefore: again, Meaning: receiptMeanings[receipt.Status]}, nil
}
