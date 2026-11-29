package connectors

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
)

// KeySize 是加密授权用的密钥长度（AES-256）。
const KeySize = 32

// sealer 加密存进库里的秘密（令牌、客户端密钥、PKCE verifier）：AES-256-GCM，每次一个随机的 nonce 放在密文前面。
// 附加数据（purpose）把密文绑在它那一行、那一栏上：搬到别的行、别的栏解不开。
type sealer struct{ aead cipher.AEAD }

func newSealer(key []byte) (*sealer, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("加密授权的密钥要 %d 字节，现在是 %d", KeySize, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &sealer{aead: aead}, nil
}

func (s *sealer) seal(plain []byte, purpose string) []byte {
	nonce := make([]byte, s.aead.NonceSize())
	_, _ = rand.Read(nonce) // crypto/rand.Read 不会失败（失败时程序直接退出）
	return s.aead.Seal(nonce, nonce, plain, []byte(purpose))
}

// errUnsealable 是解不开：密钥换了，或者数据被改过。
var errUnsealable = errors.New("加密的授权解不开（密钥换了，或者数据被改过）")

func (s *sealer) open(sealed []byte, purpose string) ([]byte, error) {
	size := s.aead.NonceSize()
	if len(sealed) < size {
		return nil, errUnsealable
	}
	plain, err := s.aead.Open(nil, sealed[:size], sealed[size:], []byte(purpose))
	if err != nil {
		return nil, errUnsealable
	}
	return plain, nil
}
