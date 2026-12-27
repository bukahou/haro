package sealing

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"testing"
)

// 加密的东西绑在用途上：换了用途、换了密钥、改过一个字节、短得不像的都解不开；同样的内容每次加密出来不一样。
func TestSealedContentIsBoundToItsPurpose(t *testing.T) {
	material := make([]byte, KeySize)
	_, _ = rand.Read(material)
	sealer, err := NewSealer(material)
	if err != nil {
		t.Fatal(err)
	}
	sealed := sealer.Seal([]byte("refresh-1"), "token:a")
	if plain, err := sealer.Open(sealed, "token:a"); err != nil || string(plain) != "refresh-1" {
		t.Errorf("解开：%q %v", plain, err)
	}
	if bytes.Equal(sealed, sealer.Seal([]byte("refresh-1"), "token:a")) || bytes.Contains(sealed, []byte("refresh")) {
		t.Error("每次要不一样，也看不出原文")
	}
	altered := bytes.Clone(sealed)
	altered[len(altered)-1] ^= 1
	other, _ := NewSealer(make([]byte, KeySize))
	for name, open := range map[string]func() ([]byte, error){
		"换了用途":   func() ([]byte, error) { return sealer.Open(sealed, "token:b") },
		"换了密钥":   func() ([]byte, error) { return other.Open(sealed, "token:a") },
		"改了一个字节": func() ([]byte, error) { return sealer.Open(altered, "token:a") },
		"太短":     func() ([]byte, error) { return sealer.Open([]byte("x"), "token:a") },
		"空的":     func() ([]byte, error) { return sealer.Open(nil, "token:a") },
	} {
		if plain, err := open(); !errors.Is(err, ErrUnsealable) || plain != nil {
			t.Errorf("%s不该解得开：%q %v", name, plain, err)
		}
	}
	for _, size := range []int{0, 5, 16, KeySize + 1} {
		if _, err := NewSealer(make([]byte, size)); err == nil {
			t.Errorf("密钥 %d 字节也收了", size)
		}
	}
}

// 库里早就存着的密文照样解得开：下面几段是这个包从连接器里分出来之前的程序写的（密钥是 0–31 这 32 个字节），写法改了这里就会失败。
func TestContentSealedEarlierStillOpens(t *testing.T) {
	material := make([]byte, KeySize)
	for i := range material {
		material[i] = byte(i)
	}
	sealer, err := NewSealer(material)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ purpose, plain, sealed string }{
		{"token:g1", "以前存的授权", "1e84e3a176c9b633e8691c689fcd10c60443f31a0eb7d4aa1a17555026b8bffaf91d8b8e9f9fd903b6c4971c71e3"},
		{"verifier:web.old", "old-verifier", "045ad37d65d215802c1a043f3627693ad2159ca246cc67bf94c13bffd1b520f19c01af698927ff27"},
		{"client_secret:https://issuer.example.com", "configured", "1332f54e0558e6638a9fb9c8f91327dfee6836716e20bfe4e2eb3fd3931b83784df337e022ff"},
	} {
		stored, err := hex.DecodeString(c.sealed)
		if err != nil {
			t.Fatal(err)
		}
		if plain, err := sealer.Open(stored, c.purpose); err != nil || string(plain) != c.plain {
			t.Errorf("%s：%q %v，应是 %q", c.purpose, plain, err, c.plain)
		}
	}
}
