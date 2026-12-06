package identifier

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"sync"
	"time"
)

var (
	uuidMu     sync.Mutex
	uuidLastMS int64
	uuidSeq    uint16
)

// NewUUIDv7 生成符合 RFC 9562 的单调递增 UUIDv7 字符串（同毫秒内通过 12-bit 计数器保序）。
func NewUUIDv7() string {
	var b [16]byte
	_, _ = rand.Read(b[6:])

	uuidMu.Lock()
	ms := time.Now().UnixMilli()
	if ms > uuidLastMS {
		uuidLastMS = ms
		uuidSeq = binary.BigEndian.Uint16(b[6:8]) & 0x0fff
	} else {
		uuidSeq = (uuidSeq + 1) & 0x0fff
		if uuidSeq == 0 {
			uuidLastMS++
		}
		ms = uuidLastMS
	}
	seq := uuidSeq
	uuidMu.Unlock()

	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)

	b[6] = 0x70 | byte((seq>>8)&0x0f)
	b[7] = byte(seq)
	b[8] = (b[8] & 0x3f) | 0x80

	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// NewLeaseToken 生成 128-bit 加密随机租约令牌。
func NewLeaseToken() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
