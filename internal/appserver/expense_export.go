package appserver

import (
	"bytes"
	"context"
	"encoding/csv"
	"regexp"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/expenses"
)

// 账目导出成表格（csv）：一笔一行，给 Excel、Numbers 打开。

// byteOrderMark 写在最前面：Excel 看到它才按 UTF-8 打开，没有的话日文、中文是乱码。
const byteOrderMark = "\ufeff"

// farFuture 是「全部」的终点。
var farFuture = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

// ExportExpenses 实现 appapi.StrictServerInterface。
func (s *Server) ExportExpenses(ctx context.Context, request appapi.ExportExpensesRequestObject) (appapi.ExportExpensesResponseObject, error) {
	person, denied := s.expensesFor(ctx)
	if denied != nil {
		return *denied, nil
	}
	filter, name := allExpenses, "expenses.csv"
	if month := deref(request.Params.Month); month != "" {
		parsed, err := s.opts.Expenses.ParseMonth(month)
		if err != nil {
			return s.expensesProblem(ctx, "读月份", err), nil
		}
		filter, name = s.opts.Expenses.MonthFilter(parsed), "expenses-"+month+".csv"
	}
	table, err := s.expenseTable(ctx, person, filter)
	if err != nil {
		return s.expensesProblem(ctx, "写账目的表格", err), nil
	}
	return appapi.ExportExpenses200TextcsvResponse{Body: bytes.NewReader(table), ContentLength: int64(len(table)),
		Headers: appapi.ExportExpenses200ResponseHeaders{ContentDisposition: new(`attachment; filename="` + name + `"`)}}, nil
}

// allExpenses 是全部账目。
var allExpenses = expenses.Filter{From: time.Unix(0, 0), To: farFuture}

// expenseTable 是 filter 里的账目写成的 csv。
func (s *Server) expenseTable(ctx context.Context, person string, filter expenses.Filter) ([]byte, error) {
	list, err := s.opts.Expenses.Expenses(ctx, person, filter)
	if err != nil {
		return nil, err
	}
	namer, err := s.categoryNamer(ctx, person)
	if err != nil {
		return nil, err
	}
	var table bytes.Buffer
	table.WriteString(byteOrderMark)
	writer := csv.NewWriter(&table)
	writer.UseCRLF = true
	header := []string{}
	for _, column := range []string{"date", "time", "merchant", "items", "category", "amount", "currency", "payment", "note"} {
		header = append(header, s.texts.say(s.languageOf(ctx), "expense_export."+column, nil))
	}
	_ = writer.Write(header) // 写进内存，不会出错
	for _, expense := range list {
		at := expense.SpentAt.In(time.Local)
		category := ""
		if expense.Category != "" {
			category = namer.category(expense.Category).Name
		}
		row := []string{at.Format(time.DateOnly), at.Format("15:04"), expense.Merchant, itemsLine(expense.Items), category, expense.Total.Decimal(), expense.Total.Currency, expense.PaymentMethod, expense.Note}
		for i := range row {
			row[i] = plainCell(row[i])
		}
		_ = writer.Write(row)
	}
	writer.Flush()
	return table.Bytes(), nil
}

// itemsLine 是明细写成的一格：各行的名字，用顿号隔开（通俗名优先）。
func itemsLine(items []expenses.Item) string {
	names := make([]string, 0, len(items))
	for _, item := range items {
		if item.PlainName != "" {
			names = append(names, item.PlainName)
			continue
		}
		names = append(names, item.Name)
	}
	return strings.Join(names, "、")
}

var numberCell = regexp.MustCompile(`^-?\d+(\.\d+)?$`)

// plainCell 让一格只是字：小票上的店名、品名是别人写的，= + - @ 开头的会被表格软件当成公式去算，前面加一个 '。数字（退款是负的）照原样。
// 换行换成空格：一笔一行。
func plainCell(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if text == "" || numberCell.MatchString(text) || !strings.ContainsRune("=+-@＝＋－＠", []rune(text)[0]) {
		return text
	}
	return "'" + text
}
