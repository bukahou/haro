// Package sealing 加密要存进库里、以后还得原样取出来的秘密（连接器的令牌、日历订阅的地址）。只用来核对、不用再看的存哈希，不用这里。
package sealing

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
)

// KeySize 是密钥的长度（AES-256）。
const KeySize = 32

// Sealer 用一把密钥加密：AES-256-GCM，每次一个随机的 nonce 放在密文前面。
// 附加数据（purpose）把密文绑在它的用途、它那一行上：搬到别的行、别的栏解不开。各处共用一把密钥时，purpose 的开头要各不相同。
type Sealer struct{ aead cipher.AEAD }

// NewSealer 用 key（正好 KeySize 字节）建好。
func NewSealer(key []byte) (*Sealer, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("加密的密钥要 %d 字节，现在是 %d", KeySize, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Sealer{aead: aead}, nil
}

// Seal 加密 plain，绑在 purpose 上。
func (s *Sealer) Seal(plain []byte, purpose string) []byte {
	nonce := make([]byte, s.aead.NonceSize())
	_, _ = rand.Read(nonce) // crypto/rand.Read 不会失败（失败时程序直接退出）
	return s.aead.Seal(nonce, nonce, plain, []byte(purpose))
}

// ErrUnsealable 是解不开：密钥换了，或者数据被改过。
var ErrUnsealable = errors.New("加密的内容解不开（密钥换了，或者数据被改过）")

// Open 解开 Seal 出来的；purpose 要和加密时一样。
func (s *Sealer) Open(sealed []byte, purpose string) ([]byte, error) {
	size := s.aead.NonceSize()
	if len(sealed) < size {
		return nil, ErrUnsealable
	}
	plain, err := s.aead.Open(nil, sealed[:size], sealed[size:], []byte(purpose))
	if err != nil {
		return nil, ErrUnsealable
	}
	return plain, nil
}
