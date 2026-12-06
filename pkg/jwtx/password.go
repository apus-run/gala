package jwtx

import "golang.org/x/crypto/bcrypt"

// Encrypt encrypts the plain text with bcrypt | Encrypt 用 bcrypt 加密明文.
func Encrypt(source string) (string, error) {
	hashedBytes, err := bcrypt.GenerateFromPassword([]byte(source), bcrypt.DefaultCost)
	return string(hashedBytes), err
}

// Compare compares the encrypted text with the plain text if it's the same
// Compare 比对密文与明文是否一致.
func Compare(hashedPassword, password string) error {
	return bcrypt.CompareHashAndPassword([]byte(hashedPassword), []byte(password))
}

// NeedsRehash reports whether hashedPassword has a bcrypt cost below [bcrypt.DefaultCost].
// Call it after [Compare] succeeds. If [bcrypt.Cost] cannot read the cost,
// NeedsRehash returns false and the parsing error.
// NeedsRehash 在 Compare 验证通过后判断 bcrypt 工作因子是否低于默认值。
func NeedsRehash(hashedPassword string) (bool, error) {
	cost, err := bcrypt.Cost([]byte(hashedPassword))
	if err != nil {
		return false, err
	}
	return cost < bcrypt.DefaultCost, nil
}
