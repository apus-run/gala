package fileserver

import (
	"context"
	"encoding/json/v2"
	"io"
	"math"
)

// ReadAllWithLimit reads a complete object of at most maxBytes and closes the stream.
// An oversized object returns nil and [ErrTooLarge]. A zero limit accepts only an
// empty object. A negative limit returns [ErrInvalidArgument].
// A read error takes precedence over a close error.
// ReadAllWithLimit 读取并关闭对象流。超过 maxBytes 时返回 nil 和 ErrTooLarge。
// 上限为零时只接受空对象，负数返回 ErrInvalidArgument。读取错误优先于关闭错误。
func ReadAllWithLimit(ctx context.Context, store Storage, key string, maxBytes int64) (data []byte, err error) {
	if maxBytes < 0 {
		return nil, invalidArgument("maxBytes must be nonnegative")
	}
	if store == nil {
		return nil, invalidArgument("storage is nil")
	}
	body, err := store.Read(ctx, key)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := body.Close(); err == nil && closeErr != nil {
			data, err = nil, closeErr
		}
	}()

	var source io.Reader = body
	if maxBytes < math.MaxInt64 {
		source = io.LimitReader(body, maxBytes+1)
	}
	data, err = io.ReadAll(source)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, ErrTooLarge
	}
	return data, nil
}

// ReadJSON reads an object with [ReadAllWithLimit] and decodes it as T using
// encoding/json/v2. On failure it returns the zero value of T and the original error.
// ReadJSON 在 maxBytes 限制内读取并解码 JSON 对象，失败时返回 T 的零值和原始错误。
func ReadJSON[T any](ctx context.Context, store Storage, key string, maxBytes int64) (T, error) {
	var zero T
	data, err := ReadAllWithLimit(ctx, store, key, maxBytes)
	if err != nil {
		return zero, err
	}
	var value T
	if err := json.Unmarshal(data, &value); err != nil {
		return zero, err
	}
	return value, nil
}
