package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"time"
)

// contextWithQuit 返回带超时的上下文，并在插件退出(quit)时一并取消在途命令。
func contextWithQuit(r *Reporter) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	return ctx, cancel
}

// decryptAES 解密 CryptoJS.AES.encrypt(plaintext, password) 生成的密文（OpenSSL 兼容格式）。
func decryptAES(secret, b64 string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, err
	}
	const magic = "Salted__"
	if len(raw) < 16 || string(raw[:8]) != magic {
		return nil, errors.New("密文不是 OpenSSL Salted 格式")
	}
	salt := raw[8:16]
	key, iv := evpBytesToKey(secret, salt, 32, 16)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	ct := raw[16:]
	if len(ct) == 0 || len(ct)%aes.BlockSize != 0 {
		return nil, errors.New("密文长度非法")
	}
	plain := make([]byte, len(ct))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, ct)
	return pkcs7Unpad(plain)
}

// evpBytesToKey 复刻 OpenSSL EVP_BytesToKey（MD5，单轮迭代），派生 key+iv。
func evpBytesToKey(password string, salt []byte, keyLen, ivLen int) (key, iv []byte) {
	need := keyLen + ivLen
	var derived, prev []byte
	for len(derived) < need {
		h := md5.New()
		h.Write(prev)
		h.Write([]byte(password))
		h.Write(salt)
		prev = h.Sum(nil)
		derived = append(derived, prev...)
	}
	return derived[:keyLen], derived[keyLen:need]
}

// pkcs7Unpad 去除 CBC 解密后尾部的 PKCS7 填充。
func pkcs7Unpad(data []byte) ([]byte, error) {
	n := len(data)
	if n == 0 {
		return nil, errors.New("解密结果为空")
	}
	pad := int(data[n-1])
	if pad < 1 || pad > aes.BlockSize || pad > n {
		return nil, errors.New("PKCS7 填充非法")
	}
	for _, b := range data[n-pad:] {
		if int(b) != pad {
			return nil, errors.New("PKCS7 填充非法")
		}
	}
	return data[:n-pad], nil
}

// encryptAES 生成与 decryptAES 兼容的 CryptoJS/OpenSSL 格式密文。
func encryptAES(secret string, plain []byte) (string, error) {
	salt := make([]byte, 8)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, iv := evpBytesToKey(secret, salt, 32, 16)
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	padded := make([]byte, len(plain)+pad)
	copy(padded, plain)
	for i := len(plain); i < len(padded); i++ {
		padded[i] = byte(pad)
	}
	ct := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, padded)
	buf := make([]byte, 0, len(ct)+16)
	buf = append(buf, []byte("Salted__")...)
	buf = append(buf, salt...)
	buf = append(buf, ct...)
	return base64.StdEncoding.EncodeToString(buf), nil
}
