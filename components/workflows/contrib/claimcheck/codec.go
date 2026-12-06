// Package claimcheck provides compression and blob offloading for workflow payloads.
package claimcheck

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/apus-run/gala/components/workflows"
)

var (
	_ workflows.Codec = (*Codec)(nil)

	emptyGzipStream = func() []byte {
		var b bytes.Buffer
		w := gzip.NewWriter(&b)
		_ = w.Close()
		return b.Bytes()
	}()

	ErrDecompressedTooLarge = errors.New("claimcheck: decompressed payload exceeds safety limit")
	ErrChecksumMismatch     = errors.New("claimcheck: blob sha256 checksum mismatch")
	ErrBlobStoreMissing     = errors.New("claimcheck: payload references external blob but no BlobStore is configured")
)

const (
	rawPayload              = 0
	wrappedPayload          = 1
	envelopeVersion         = 1
	defaultCompressMinBytes = 4 * 1024
	defaultOffloadMinBytes  = 64 * 1024
	defaultMaxDecompressed  = 16 * 1024 * 1024
	defaultIOTimeout        = 10 * time.Second
)

// BlobStore stores and retrieves immutable payloads by key.
type BlobStore interface {
	Put(ctx context.Context, key string, data []byte) error
	Get(ctx context.Context, key string) ([]byte, error)
}

// BlobDeleter is an optional interface implemented by BlobStore backends that
// support deleting offloaded blobs during offline retention/GC sweeps.
// Because claimcheck uses content-addressed keys within a UTC day, callers
// should only delete keys once no active run can still reference them.
type BlobDeleter interface {
	Delete(ctx context.Context, key string) error
}

// Compressor 允许按需替换为 zstd / snappy 等更高压缩率算法，默认内置零依赖 GzipCompressor。
type Compressor interface {
	Name() string
	Compress(src []byte) ([]byte, error)
	Decompress(src []byte, maxBytes int64) ([]byte, error)
}

type envelope struct {
	Version int    `json:"$gala_cc"`
	Enc     string `json:"enc,omitempty"`      // 压缩算法名（空表示未压缩）
	Data    string `json:"data,omitempty"`     // 内联 Base64 数据（与 Blob 互斥）
	Blob    string `json:"blob,omitempty"`     // 外部对象存储 Key
	SHA256  string `json:"sha256,omitempty"`   // 外部对象完整性校验和
	RawSize int    `json:"raw_size,omitempty"` // 原始未压缩字节数（便于排障观测）
}

// Codec 是符合 workflows.Codec 的装饰器，透明提供压缩与大载荷 Claim-Check 卸载。
type Codec struct {
	inner             workflows.Codec
	blobs             BlobStore
	compressor        Compressor
	decoders          map[string]Compressor // 支持平滑切换压缩算法（如 gzip -> zstd）同时兼容历史数据
	compressThreshold int
	offloadThreshold  int
	maxDecompressed   int64
	keyPrefix         string
	ioTimeout         time.Duration
	verifyChecksum    bool
	clock             func() time.Time
}

type Option func(*Codec)

func WithBlobStore(store BlobStore) Option {
	return func(c *Codec) { c.blobs = store }
}

// WithCompressor 设置写入时使用的压缩器；传 nil 可关闭压缩仅保留大载荷卸载。
func WithCompressor(comp Compressor) Option {
	return func(c *Codec) {
		c.compressor = comp
		if comp != nil {
			c.decoders[comp.Name()] = comp
		}
	}
}

// WithFallbackDecoder 注册只读解压器，用于算法升级期间平滑解码历史已落盘数据。
func WithFallbackDecoder(comp Compressor) Option {
	return func(c *Codec) {
		if comp != nil {
			c.decoders[comp.Name()] = comp
		}
	}
}

func WithCompressThreshold(bytes int) Option {
	return func(c *Codec) { c.compressThreshold = bytes }
}

func WithOffloadThreshold(bytes int) Option {
	return func(c *Codec) { c.offloadThreshold = bytes }
}

func WithMaxDecompressedBytes(limit int64) Option {
	return func(c *Codec) {
		if limit > 0 {
			c.maxDecompressed = limit
		}
	}
}

func WithKeyPrefix(prefix string) Option {
	return func(c *Codec) {
		prefix = strings.Trim(prefix, "/")
		if prefix != "" {
			c.keyPrefix = prefix + "/"
		}
	}
}

// WithIOTimeout limits each BlobStore read and write within the caller's context.
func WithIOTimeout(d time.Duration) Option {
	return func(c *Codec) {
		if d > 0 {
			c.ioTimeout = d
		}
	}
}

func WithVerifyChecksum(enable bool) Option {
	return func(c *Codec) { c.verifyChecksum = enable }
}

func New(inner workflows.Codec, opts ...Option) *Codec {
	if inner == nil {
		inner = workflows.JSONCodec{}
	}
	gzipComp := NewGzipCompressor(gzip.DefaultCompression)
	c := &Codec{
		inner:             inner,
		compressor:        gzipComp,
		decoders:          map[string]Compressor{gzipComp.Name(): gzipComp},
		compressThreshold: defaultCompressMinBytes,
		offloadThreshold:  defaultOffloadMinBytes,
		maxDecompressed:   defaultMaxDecompressed,
		keyPrefix:         "workflows/v2/blobs/",
		ioTimeout:         defaultIOTimeout,
		verifyChecksum:    true,
		clock:             func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

func (c *Codec) ID() string { return "claimcheck/v1/" + c.inner.ID() }

func (c *Codec) Marshal(ctx context.Context, v any) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := c.inner.Marshal(ctx, v)
	if err != nil {
		return nil, err
	}

	needCompress := c.compressor != nil && c.compressThreshold > 0 && len(raw) >= c.compressThreshold &&
		int64(len(raw)) <= c.maxDecompressed
	needOffload := c.blobs != nil && c.offloadThreshold > 0 && len(raw) >= c.offloadThreshold
	if !needCompress && !needOffload {
		return append([]byte{rawPayload}, raw...), nil
	}

	payload := raw
	enc := ""
	if needCompress {
		compressed, compErr := c.compressor.Compress(raw)
		if compErr != nil {
			return nil, fmt.Errorf("claimcheck: compress payload: %w", compErr)
		}
		if len(compressed) < len(raw) {
			payload = compressed
			enc = c.compressor.Name()
		}
	}

	if c.blobs != nil && c.offloadThreshold > 0 && len(payload) >= c.offloadThreshold {
		sum := sha256.Sum256(payload)
		hexSum := hex.EncodeToString(sum[:])
		datePart := c.clock().Format("2006-01-02")
		key := fmt.Sprintf("%s%s/%s/%s", c.keyPrefix, datePart, hexSum[:2], hexSum)

		ioCtx, cancel := context.WithTimeout(ctx, c.ioTimeout)
		defer cancel()
		if putErr := c.blobs.Put(ioCtx, key, payload); putErr != nil {
			return nil, fmt.Errorf("%w: claimcheck put blob %q: %w", workflows.ErrCodecIO, key, putErr)
		}

		wrapped, err := json.Marshal(envelope{
			Version: envelopeVersion,
			Enc:     enc,
			Blob:    key,
			SHA256:  hexSum,
			RawSize: len(raw),
		})
		if err != nil {
			return nil, err
		}
		return append([]byte{wrappedPayload}, wrapped...), nil
	}

	if enc != "" {
		wrapped, wrapErr := json.Marshal(envelope{
			Version: envelopeVersion,
			Enc:     enc,
			Data:    base64.StdEncoding.EncodeToString(payload),
			RawSize: len(raw),
		})
		if wrapErr != nil {
			return nil, wrapErr
		}
		if len(wrapped) < len(raw) {
			return append([]byte{wrappedPayload}, wrapped...), nil
		}
	}

	return append([]byte{rawPayload}, raw...), nil
}

func (c *Codec) Unmarshal(ctx context.Context, data []byte, v any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(data) == 0 {
		return errors.New("claimcheck: missing payload frame")
	}
	switch data[0] {
	case rawPayload:
		return c.inner.Unmarshal(ctx, data[1:], v)
	case wrappedPayload:
	default:
		return fmt.Errorf("claimcheck: unknown payload frame %d", data[0])
	}

	var env envelope
	if err := json.Unmarshal(data[1:], &env); err != nil {
		return fmt.Errorf("claimcheck: invalid envelope: %w", err)
	}
	if env.Version != envelopeVersion || (env.Blob != "" && env.Data != "") {
		return errors.New("claimcheck: unsupported envelope")
	}

	var payload []byte
	var err error

	switch {
	case env.Blob != "":
		if c.blobs == nil {
			return fmt.Errorf("%w: %w", workflows.ErrCodecUnavailable, ErrBlobStoreMissing)
		}
		ioCtx, cancel := context.WithTimeout(ctx, c.ioTimeout)
		defer cancel()
		payload, err = c.blobs.Get(ioCtx, env.Blob)
		if err != nil {
			return fmt.Errorf("%w: claimcheck get blob %q: %w", workflows.ErrCodecIO, env.Blob, err)
		}
		if c.verifyChecksum && env.SHA256 != "" {
			sum := sha256.Sum256(payload)
			if hex.EncodeToString(sum[:]) != env.SHA256 {
				return fmt.Errorf("%w: blob %q", ErrChecksumMismatch, env.Blob)
			}
		}

	case env.Data != "":
		payload, err = base64.StdEncoding.DecodeString(env.Data)
		if err != nil {
			return fmt.Errorf("claimcheck: decode inline base64: %w", err)
		}

	default:
		return errors.New("claimcheck: invalid envelope with neither blob nor data")
	}

	if env.Enc != "" {
		dec, ok := c.decoders[env.Enc]
		if !ok {
			return fmt.Errorf("claimcheck: unsupported compression encoding %q", env.Enc)
		}
		payload, err = dec.Decompress(payload, c.maxDecompressed)
		if err != nil {
			return fmt.Errorf("claimcheck: decompress (%s): %w", env.Enc, err)
		}
	}

	return c.inner.Unmarshal(ctx, payload, v)
}

// BlobKey returns the external blob key referenced by data if it was encoded as
// a claimcheck blob envelope.
func (c *Codec) BlobKey(data []byte) (string, bool) {
	if len(data) < 2 || data[0] != wrappedPayload {
		return "", false
	}
	var env envelope
	if err := json.Unmarshal(data[1:], &env); err != nil || env.Version != envelopeVersion || env.Blob == "" || env.Data != "" {
		return "", false
	}
	return env.Blob, true
}

// DeleteBlob deletes an offloaded blob when the configured BlobStore implements
// BlobDeleter. It returns nil without error if key is empty.
func (c *Codec) DeleteBlob(ctx context.Context, key string) error {
	if key == "" {
		return nil
	}
	if c.blobs == nil {
		return fmt.Errorf("%w: %w", workflows.ErrCodecUnavailable, ErrBlobStoreMissing)
	}
	deleter, ok := c.blobs.(BlobDeleter)
	if !ok {
		return fmt.Errorf("%w: blob store does not support deletion", workflows.ErrCodecUnavailable)
	}
	ioCtx, cancel := context.WithTimeout(ctx, c.ioTimeout)
	defer cancel()
	if err := deleter.Delete(ioCtx, key); err != nil {
		return fmt.Errorf("%w: claimcheck delete blob %q: %w", workflows.ErrCodecIO, key, err)
	}
	return nil
}

// ---- 内置零依赖 Gzip 压缩器（sync.Pool 复用降低 GC 压力） ----

type GzipCompressor struct {
	level      int
	writerPool sync.Pool
	readerPool sync.Pool
}

func NewGzipCompressor(level int) *GzipCompressor {
	return &GzipCompressor{level: level}
}

func (*GzipCompressor) Name() string { return "gzip" }

func (g *GzipCompressor) Compress(src []byte) ([]byte, error) {
	var buf bytes.Buffer
	var gw *gzip.Writer
	if pooled := g.writerPool.Get(); pooled != nil {
		gw = pooled.(*gzip.Writer)
		gw.Reset(&buf)
	} else {
		var err error
		gw, err = gzip.NewWriterLevel(&buf, g.level)
		if err != nil {
			return nil, err
		}
	}

	_, writeErr := gw.Write(src)
	closeErr := gw.Close()
	gw.Reset(io.Discard)
	g.writerPool.Put(gw)

	if writeErr != nil {
		return nil, writeErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return buf.Bytes(), nil
}

func (g *GzipCompressor) Decompress(src []byte, maxBytes int64) ([]byte, error) {
	if maxBytes < 0 {
		return nil, fmt.Errorf("claimcheck: negative decompression limit %d", maxBytes)
	}
	sr := bytes.NewReader(src)
	var gr *gzip.Reader
	var err error

	if pooled := g.readerPool.Get(); pooled != nil {
		gr = pooled.(*gzip.Reader)
		err = gr.Reset(sr)
	} else {
		gr, err = gzip.NewReader(sr)
	}
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = gr.Close()
		// Detach the pooled reader from src so large compressed buffers can be GC'd.
		if gr.Reset(bytes.NewReader(emptyGzipStream)) == nil {
			g.readerPool.Put(gr)
		}
	}()

	limit := maxBytes
	if limit < math.MaxInt64 {
		limit++
	}
	limited := io.LimitReader(gr, limit)
	out, readErr := io.ReadAll(limited)
	if readErr != nil {
		return nil, readErr
	}
	if int64(len(out)) > maxBytes {
		return nil, fmt.Errorf("%w (limit=%d bytes)", ErrDecompressedTooLarge, maxBytes)
	}
	return out, nil
}
