# pkg/crypt

纯标准库实现的 AES-256-GCM 字符串加密包，支持密钥轮换、AAD（附加认证数据）绑定与基于 HKDF-SHA256 的作用域子密钥派生。`Encrypter` 并发安全，且实现了 `fmt.Formatter` 以防止密钥材料泄露到日志或诊断输出中。

## 安装

```bash
go get github.com/apus-run/gala/pkg/crypt
```

## 快速开始

```go
enc, err := crypt.New(currentKey, previousKey)
if err != nil {
	return err
}

// 基础加解密（等价于 AAD 为 nil）
cipher := enc.EncryptString("secret-token")
plain, usedPrev, err := enc.DecryptString(cipher)
if err != nil {
	return err
}
if usedPrev {
	// 可按需用当前密钥重新加密写回
	cipher = enc.EncryptString(plain)
}
```

## AAD 上下文绑定

通过 `EncryptStringWithAAD` / `DecryptStringWithAAD` 将密文绑定到租户、表、列或记录 ID 等可信上下文，防止跨记录密文替换攻击。AAD 不写入密文输出；非空 AAD 解密失败时绝不回退到空 AAD。

```go
aad := []byte("tenant:42/table:users/col:phone/id:1001")
sealed := enc.EncryptStringWithAAD("13800138000", aad)

plain, usedPrev, err := enc.DecryptStringWithAAD(sealed, aad)
```

## 作用域子密钥派生与轮换

`Derive(scope)` 使用 HKDF-SHA256（`info = "gala/crypt/v1:" + scope`）从当前密钥及全部历史密钥派生独立的子 `Encrypter`，完整保留轮换顺序。`scope` 不可为空白字符串，非空作用域按原始字节区分。

```go
tenantEnc, err := enc.Derive("tenant:42")
if err != nil {
	return err
}
sealed := tenantEnc.EncryptString("api-key")
```

## 安全与使用说明

- **密钥长度与生命周期**：`New` 严格要求每把密钥为 32 字节，构造时即提取 HKDF PRK，不长期持有原始 AES 密钥切片；调用方在 `New` 返回后可立即清空入参切片。
- **格式兼容性**：密文采用标准带填充 Base64（拒绝内嵌换行符），与历史无 AAD 密文完全兼容；`nil` 与空切片 `[]byte{}` AAD 等价。
- **诊断脱敏**：`Encrypter` 通过私有指针持有派生材料并实现 `Format`，`%v`、`%+v`、`%#v`、`%x` 与 `slog` 均输出 `[redacted encrypter]`。
- **加密次数上限**：遵循 AES-GCM 随机 nonce 安全边界，单把密钥跨所有实例最多加密 $2^{32}$ 条消息；高频调用 `Derive` 时建议由调用方按作用域缓存并在轮换时替换。
