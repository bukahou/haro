package webaddress

import "testing"

func TestKeyTreatsVariantsAsOnePage(t *testing.T) {
	want := Key("https://example.com/item/1")
	for _, variant := range []string{"https://EXAMPLE.com/item/1/", " https://example.com/item/1#top ", "HTTPS://example.com/item/1"} {
		if got := Key(variant); got != want {
			t.Errorf("Key(%q) = %q，应和 %q 是同一个", variant, got, want)
		}
	}
	if Key("https://example.com/item/1?page=2") == want {
		t.Error("参数不同的是另一页")
	}
}

func TestSite(t *testing.T) {
	for raw, want := range map[string]string{"https://www.Example.com/a": "example.com", "http://docs.example.org:8080/x": "docs.example.org",
		"javascript:alert(1)": "", "不是网址": "", "//example.com/a": ""} {
		if got := Site(raw); got != want {
			t.Errorf("Site(%q) = %q，应为 %q", raw, got, want)
		}
	}
}
