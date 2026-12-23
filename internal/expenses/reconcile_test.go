package expenses

import (
	"slices"
	"testing"
)

// lopia 是一张外税的超市小票（18 样，两行折扣；明细是税前价）：小计 7134、税 570、合计 7704。
func lopia() Draft {
	no := false
	amounts := []string{"159", "175", "209", "85", "899", "450", "159", "798", "159", "-48", "159", "399", "199", "250", "955", "722", "540",
		"399", "666", "-200"}
	draft := Draft{Currency: "JPY", Subtotal: "7134", Tax: "570", Total: "7704", ItemsIncludeTax: &no, Uncertain: []string{"payment_method"}}
	for _, amount := range amounts {
		draft.Items = append(draft.Items, DraftItem{Name: "x", Amount: amount})
	}
	return draft
}

func TestReconcile(t *testing.T) {
	yes, no := true, false
	cases := []struct {
		name      string
		draft     func() Draft
		checks    []string
		uncertain []string
	}{
		{"都对上", lopia, nil, []string{"payment_method"}},
		{"重叠的几行算了两次", func() Draft {
			draft := lopia()
			draft.Items = append(draft.Items, draft.Items[10:14]...)
			return draft
		}, []string{MismatchItemsSubtotal}, []string{"payment_method", "items"}},
		{"漏了折扣行", func() Draft {
			draft := lopia()
			draft.Items = slices.DeleteFunc(draft.Items, func(item DraftItem) bool { return item.Amount[0] == '-' })
			return draft
		}, []string{MismatchItemsSubtotal}, []string{"payment_method", "items"}},
		{"合计抄错", func() Draft {
			draft := lopia()
			draft.Total = "7804"
			return draft
		}, []string{MismatchSubtotalTax}, []string{"payment_method", "total"}},
		{"内税：小计 = 合计，税是其中", func() Draft {
			return Draft{Currency: "JPY", Subtotal: "1080", Tax: "80", Total: "1080", ItemsIncludeTax: &yes,
				Items: []DraftItem{{Amount: "540"}, {Amount: "540"}}}
		}, nil, nil},
		{"不知道含不含税：内税的票照样对上", func() Draft {
			return Draft{Currency: "JPY", Subtotal: "1080", Tax: "80", Total: "1080", Items: []DraftItem{{Amount: "1080"}}}
		}, nil, nil},
		{"不知道含不含税、没有小计：明细 = 合计", func() Draft {
			return Draft{Currency: "USD", Total: "12.50", Items: []DraftItem{{Amount: "10"}, {Amount: "2.5"}}}
		}, nil, nil},
		{"不知道含不含税、哪个都对不上：报小计", func() Draft {
			return Draft{Currency: "JPY", Subtotal: "1000", Total: "1100", Items: []DraftItem{{Amount: "900"}}}
		}, []string{MismatchItemsSubtotal}, []string{"items"}},
		{"不含税却没写小计：明细不核对", func() Draft {
			return Draft{Currency: "JPY", Total: "1100", ItemsIncludeTax: &no, Items: []DraftItem{{Amount: "900"}}}
		}, nil, nil},
		{"内税、明细和小计对得上、合计读错", func() Draft {
			return Draft{Currency: "JPY", Subtotal: "3980", Tax: "295", Total: "398", ItemsIncludeTax: &yes, Items: []DraftItem{{Amount: "3980"}}}
		}, []string{MismatchItemsTotal}, []string{"total"}},
		{"看不出含不含税、没读到税、合计读错", func() Draft {
			return Draft{Currency: "JPY", Subtotal: "3980", Total: "3930", Items: []DraftItem{{Amount: "3980"}}}
		}, []string{MismatchItemsTotal}, []string{"total"}},
		{"看不出含不含税、小计加税是合计：对上", func() Draft {
			return Draft{Currency: "JPY", Subtotal: "1000", Tax: "80", Total: "1080", Items: []DraftItem{{Amount: "1000"}}}
		}, nil, nil},
		{"外税、没有小计：明细加税要是合计", func() Draft {
			return Draft{Currency: "JPY", Tax: "80", Total: "1980", ItemsIncludeTax: &no, Items: []DraftItem{{Amount: "1000"}}}
		}, []string{MismatchSubtotalTax}, []string{"total"}},
		{"外税、没有小计、对得上", func() Draft {
			return Draft{Currency: "JPY", Tax: "80", Total: "1080", ItemsIncludeTax: &no, Items: []DraftItem{{Amount: "1000"}}}
		}, nil, nil},
		{"币种读不了：不核对", func() Draft {
			return Draft{Currency: "", Total: "1", Items: []DraftItem{{Amount: "2"}}}
		}, nil, nil},
		{"有一行金额读不了：明细不核对", func() Draft {
			return Draft{Currency: "JPY", Total: "100", Items: []DraftItem{{Amount: "abc"}}}
		}, nil, nil},
	}
	for _, c := range cases {
		original := c.draft()
		got := reconcile(original)
		var checks []string
		for _, mismatch := range got.Mismatches {
			checks = append(checks, mismatch.Check)
		}
		if !slices.Equal(checks, c.checks) || !slices.Equal(got.Uncertain, c.uncertain) {
			t.Errorf("%s：对不上 %v（要 %v），拿不准 %v（要 %v）", c.name, checks, c.checks, got.Uncertain, c.uncertain)
		}
	}
	draft := lopia()
	draft.Items = draft.Items[:len(draft.Items)-1] // 漏了最后一行折扣：多出 200
	if got := reconcile(draft).Mismatches; len(got) != 1 || got[0].Got != "7334" || got[0].Want != "7134" {
		t.Errorf("差多少：%+v", got)
	}
	if !slices.Equal(draft.Uncertain, []string{"payment_method"}) {
		t.Errorf("改了调用方手里的草稿：%v", draft.Uncertain)
	}
}

// 对上、对不上、没法核对分开：没有对不上的地方，也可能只是没东西可比。
func TestReconciliation(t *testing.T) {
	yes, no := true, false
	line := func(amounts ...string) []DraftItem {
		var items []DraftItem
		for _, amount := range amounts {
			items = append(items, DraftItem{Name: "x", Amount: amount})
		}
		return items
	}
	for name, c := range map[string]struct {
		draft          Draft
		result, reason string
	}{
		"外税":        {lopia(), ReconciledMatched, ""},
		"内税":        {Draft{Currency: "JPY", Tax: "80", Total: "1080", ItemsIncludeTax: &yes, Items: line("1100", "-20")}, ReconciledMatched, ""},
		"看不出，加上税正好": {Draft{Currency: "JPY", Tax: "80", Total: "1080", Items: line("1000")}, ReconciledMatched, ""},
		"外税、没读到税、正好是合计": {Draft{Currency: "JPY", Total: "1000", ItemsIncludeTax: &no, Items: line("1000")}, ReconciledUnverifiable, UnverifiableTax},
		"外税、写着免税":       {Draft{Currency: "JPY", Tax: "0", Total: "1000", ItemsIncludeTax: &no, Items: line("1000")}, ReconciledMatched, ""},
		"差 1 块":         {Draft{Currency: "JPY", Total: "1081", ItemsIncludeTax: &yes, Items: line("1080")}, ReconciledMismatched, ""},
		"小计对上、合计不一样":    {Draft{Currency: "JPY", Subtotal: "1000", Total: "1100", ItemsIncludeTax: &yes, Items: line("1000")}, ReconciledMismatched, ""},
		"没有合计":          {Draft{Currency: "JPY", Subtotal: "1000", Items: line("1000")}, ReconciledUnverifiable, UnverifiableTotal},
		"刷卡单，没有明细":      {Draft{Currency: "JPY", Total: "1000"}, ReconciledUnverifiable, UnverifiableItems},
		"有一行没读出来":       {Draft{Currency: "JPY", Total: "1000", Items: line("500", "")}, ReconciledUnverifiable, UnverifiableItems},
		"外税、没读到税":       {Draft{Currency: "JPY", Total: "1080", ItemsIncludeTax: &no, Items: line("1000")}, ReconciledUnverifiable, UnverifiableTax},
		"外税、小计对上、没读到税":  {Draft{Currency: "JPY", Subtotal: "1000", Total: "1080", ItemsIncludeTax: &no, Items: line("1000")}, ReconciledUnverifiable, UnverifiableTax},
		"币种读不出来":        {Draft{Currency: "?", Total: "1000", Items: line("1000")}, ReconciledUnverifiable, UnverifiableCurrency},
		"有小数的币种":        {Draft{Currency: "USD", Tax: "0.99", Total: "12.34", ItemsIncludeTax: &no, Items: line("11.35")}, ReconciledMatched, ""},
	} {
		if result, reason := reconcile(c.draft).Reconciliation(); result != c.result || reason != c.reason {
			t.Errorf("%s：%s %s，应为 %s %s", name, result, reason, c.result, c.reason)
		}
	}
}

// 倒推：只有一行读不出、别的都清楚、算出来整张对得上时才算，并标明是算的；拿不准该怎么算的那一行空着。
func TestDeriveAmount(t *testing.T) {
	yes, no := true, false
	blank := func(draft Draft, row int) Draft {
		draft.Items = slices.Clone(draft.Items)
		draft.Items[row].Amount = ""
		return draft
	}
	simple := func(change func(*Draft)) Draft {
		draft := Draft{Currency: "JPY", Total: "1000", ItemsIncludeTax: &yes, Items: []DraftItem{{Name: "a", Amount: "300"}, {Name: "b"}, {Name: "c", Amount: "200"}}}
		change(&draft)
		return draft
	}
	for name, c := range map[string]struct {
		draft Draft
		row   int
		want  string // 空 = 不算
	}{
		"外税：和小计比":         {blank(lopia(), 4), 4, "899"},
		"外税、没有小计：减去税":     {simple(func(d *Draft) { d.ItemsIncludeTax, d.Tax = &no, "80" }), 1, "420"},
		"内税：税是其中，不减":      {simple(func(d *Draft) { d.Tax = "74" }), 1, "500"},
		"看不出含不含税，小计就是合计":  {simple(func(d *Draft) { d.ItemsIncludeTax, d.Subtotal, d.Tax = nil, "1000", "74" }), 1, "500"},
		"看不出含不含税，小计加税是合计": {simple(func(d *Draft) { d.ItemsIncludeTax, d.Subtotal, d.Tax = nil, "926", "74" }), 1, "426"},
		"看不出、没有小计也没有税":    {simple(func(d *Draft) { d.ItemsIncludeTax = nil }), 1, "500"},
		"有折扣行":            {simple(func(d *Draft) { d.Items[2] = DraftItem{Name: "割引", Amount: "-50", DiscountOf: new(0)} }), 1, "750"},
		"读不出的是折扣":         {simple(func(d *Draft) { d.Items[1].DiscountOf, d.Items[2].Amount = new(0), "800" }), 1, "-100"},
		"写的不是数":           {simple(func(d *Draft) { d.Items[1].Amount = "?" }), 1, "500"},
		"数量乘单价合得上":        {simple(func(d *Draft) { d.Items[1].Quantity, d.Items[1].UnitPrice = "2", "250" }), 1, "500"},

		"数量乘单价合不上":          {simple(func(d *Draft) { d.Items[1].Quantity, d.Items[1].UnitPrice = "2", "300" }), 1, ""},
		"看不出含不含税、税另写着":      {simple(func(d *Draft) { d.ItemsIncludeTax, d.Tax = nil, "74" }), 1, ""},
		"两行读不出":             {simple(func(d *Draft) { d.Items[0].Amount = "" }), 1, ""},
		"没有合计":              {simple(func(d *Draft) { d.Total = "" }), 1, ""},
		"外税、没读到税":           {simple(func(d *Draft) { d.ItemsIncludeTax, d.Subtotal = &no, "900" }), 1, ""},
		"别的行也拿不准":           {simple(func(d *Draft) { d.Items[0].Uncertain = []string{"amount"} }), 1, ""},
		"合计拿不准":             {simple(func(d *Draft) { d.Uncertain = []string{"total"} }), 1, ""},
		"可能重复、漏了行":          {simple(func(d *Draft) { d.Uncertain = []string{"items"} }), 1, ""},
		"重叠的两行只有一行读得出：差是 0": {simple(func(d *Draft) { d.Items[2].Amount = "700" }), 1, ""},
		"重复算了行，减出来是负的":      {simple(func(d *Draft) { d.Items[2].Amount = "900" }), 1, ""},
		"折扣减出来是正的":          {simple(func(d *Draft) { d.Items[1].DiscountOf = new(0) }), 1, ""},
		"内税、小计和合计不一样（服务费）":  {simple(func(d *Draft) { d.Subtotal = "900" }), 1, ""},
	} {
		original := slices.Clone(c.draft.Items)
		got := deriveAmount(c.draft)
		row := got.Items[c.row]
		if row.Amount != c.want || row.AmountDerived != (c.want != "") || !slices.Contains(row.Uncertain, "amount") {
			t.Errorf("%s：%+v，应为 %q", name, row, c.want)
		}
		if result, reason := reconcile(got).Reconciliation(); c.want != "" && (result != ReconciledUnverifiable || reason != UnverifiableDerived || len(reconcile(got).Mismatches) > 0) {
			t.Errorf("%s：倒推的不算对上了账（%s %s）", name, result, reason)
		}
		if !slices.EqualFunc(c.draft.Items, original, func(a, b DraftItem) bool { return a.Amount == b.Amount && len(a.Uncertain) == len(b.Uncertain) }) {
			t.Errorf("%s：改了调用方手里的草稿", name)
		}
	}
	if whole := deriveAmount(lopia()); slices.ContainsFunc(whole.Items, func(item DraftItem) bool { return item.AmountDerived || len(item.Uncertain) > 0 }) {
		t.Error("都读得出的不动")
	}
}
