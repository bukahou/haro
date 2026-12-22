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
