package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"strings"
)

const (
	secretPrefixV1    = "v1:"
	secretPrefixPlain = "plain:"
)

type secretCipher struct {
	key []byte
}

func newSecretCipher(rawKey string) *secretCipher {
	trimmed := strings.TrimSpace(rawKey)
	if trimmed == "" {
		return &secretCipher{}
	}
	sum := sha256.Sum256([]byte(trimmed))
	return &secretCipher{key: sum[:]}
}

func (c *secretCipher) encrypting() bool {
	return len(c.key) == 32
}

func (c *secretCipher) seal(plain string) (string, error) {
	if !c.encrypting() {
		return secretPrefixPlain + plain, nil
	}
	block, err := aes.NewCipher(c.key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return secretPrefixV1 + base64.StdEncoding.EncodeToString(sealed), nil
}

func (c *secretCipher) open(stored string) (string, error) {
	if strings.HasPrefix(stored, secretPrefixPlain) {
		return strings.TrimPrefix(stored, secretPrefixPlain), nil
	}
	if !strings.HasPrefix(stored, secretPrefixV1) {
		return "", errors.New("发信服务商密码格式无法识别，请重新填写密码/授权码")
	}
	if !c.encrypting() {
		return "", errors.New("未配置 MAIL_ENCRYPTION_KEY，无法解密发信服务商密码")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, secretPrefixV1))
	if err != nil {
		return "", errors.New("发信服务商密码密文损坏，请重新填写密码/授权码")
	}
	block, err := aes.NewCipher(c.key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(raw) <= gcm.NonceSize() {
		return "", errors.New("发信服务商密码密文损坏，请重新填写密码/授权码")
	}
	nonce, ciphertext := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", errors.New("发信服务商密码解密失败，请检查 MAIL_ENCRYPTION_KEY 是否与加密时一致")
	}
	return string(plain), nil
}

func isEncryptedSecret(stored string) bool {
	return strings.HasPrefix(stored, secretPrefixV1)
}
