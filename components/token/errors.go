package token

import "errors"

var (
	// ErrEmptyUserID means the user id is empty | 用户 ID 为空.
	ErrEmptyUserID = errors.New("token: user id is empty")
	// ErrEmptyToken means the token string is empty | 令牌串为空.
	ErrEmptyToken = errors.New("token: token is empty")
	// ErrEmptyJWTSecret means the jwt secret key is empty | JWT 密钥为空.
	ErrEmptyJWTSecret = errors.New("token: jwt secret key is empty")
	// ErrWeakJWTSecret means the HMAC secret is shorter than the hash output
	// that RFC 7518 §3.2 requires | 密钥短于 RFC 7518 §3.2 要求的哈希输出长度.
	ErrWeakJWTSecret = errors.New("token: jwt secret key is too short")
	// ErrInvalidToken means the token is invalid | 令牌无效.
	ErrInvalidToken = errors.New("token: invalid token")
	// ErrUnsupportedTokenStyle means the token style is not supported | 不支持的令牌风格.
	ErrUnsupportedTokenStyle = errors.New("token: unsupported token style")
	// ErrUnsupportedAlgorithm means the jwt signing algorithm is not supported | 不支持的 JWT 签名算法.
	ErrUnsupportedAlgorithm = errors.New("token: unsupported jwt signing algorithm")
	// ErrGenerateToken means token generation failed | 令牌生成失败.
	ErrGenerateToken = errors.New("token: failed to generate token")
	// ErrMissingToken means no token in the Authorization header or cookie | Authorization 头与 cookie 中都没有令牌.
	ErrMissingToken = errors.New("token: no token in Authorization header or cookie")
	// ErrXSRFMismatch means the xsrf token does not match | XSRF 令牌不匹配.
	ErrXSRFMismatch = errors.New("token: xsrf token mismatch")
)
