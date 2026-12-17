package fileserver_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apus-run/gala/components/fileserver"
	"github.com/apus-run/gala/components/fileserver/filestore"
	"github.com/apus-run/gala/components/fileserver/internal/iox"
)

func TestStorageContract(t *testing.T) {
	local := func(opts ...filestore.Option) storageFactory {
		return func(t *testing.T) fileserver.Storage {
			t.Helper()
			s, err := filestore.New(t.TempDir(), opts...)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			return s
		}
	}
	for _, tc := range []struct {
		name     string
		open     storageFactory
		metadata bool
	}{
		{"memory", func(*testing.T) fileserver.Storage { return NewMemStore() }, true},
		{"local", local(), false},
		{"local without sync", local(filestore.WithDurability(filestore.SyncNone)), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, c := range storageCases() {
				t.Run(c.name, func(t *testing.T) { c.run(t, tc.open(t), tc.metadata) })
			}
			runOpenSuite(t, tc.open)
		})
	}
}

// MemStore is the in-process Fake; it implements Storage and all the optional
// semantics. It is for tests only: no persistence, and it does not model
// durability or failures under concurrency. The zero value is not usable;
// create one with NewMemStore.
// MemStore 是进程内的 Fake，实现 Storage 与全部可选语义。
// 它只用于测试：没有持久化，也不模拟耐久性与并发下的故障。零值不可用，请用 NewMemStore 创建。
type MemStore struct {
	mu      sync.Mutex
	objects map[string]memObject
}

var _ fileserver.Storage = (*MemStore)(nil)
var _ fileserver.Opener = (*MemStore)(nil)

type memObject struct {
	data        []byte // Not modified in place after write; readers may safely hold the snapshot | 写入后不再原地修改，读者可以安全地持有快照
	contentType string
	metadata    map[string]string
	modTime     time.Time
}

// NewMemStore creates an empty Fake.
// NewMemStore 创建一个空的 Fake。
func NewMemStore() *MemStore {
	return &MemStore{objects: make(map[string]memObject)}
}

// Upload implements Uploader.
// Upload 实现 Uploader。
func (m *MemStore) Upload(ctx context.Context, key string, r io.Reader, opts ...fileserver.UploadOpt) error {
	const op = "Upload"
	if err := validateEntry(ctx, key); err != nil {
		return opError(op, key, err)
	}
	uo, err := fileserver.NewUploadOptions(opts...)
	if err != nil {
		return opError(op, key, err)
	}
	if r == nil {
		return opError(op, key, fmt.Errorf("%w: reader is nil", fileserver.ErrInvalidArgument))
	}
	data, err := readBody(ctx, r, uo)
	if err != nil {
		return opError(op, key, err)
	}

	m.mu.Lock()
	if _, exists := m.objects[key]; exists && uo.IfNotExists() {
		m.mu.Unlock()
		return opError(op, key, fmt.Errorf("%w: object already exists", fileserver.ErrConflict))
	}
	m.objects[key] = memObject{
		data:        data,
		contentType: uo.ContentType(),
		metadata:    uo.Metadata(),
		modTime:     time.Now(),
	}
	m.mu.Unlock()

	size := int64(len(data))
	report(ctx, uo.Progress(), key, size, size)
	return nil
}

// Download implements Downloader.
// Download 实现 Downloader。
func (m *MemStore) Download(ctx context.Context, key string, w io.WriterAt, opts ...fileserver.DownloadOpt) error {
	const op = "Download"
	if err := validateEntry(ctx, key); err != nil {
		return opError(op, key, err)
	}
	do, err := fileserver.NewDownloadOptions(opts...)
	if err != nil {
		return opError(op, key, err)
	}
	if w == nil {
		return opError(op, key, fmt.Errorf("%w: writer is nil", fileserver.ErrInvalidArgument))
	}
	data, err := m.snapshot(key)
	if err != nil {
		return opError(op, key, err)
	}
	off, length := do.Range()
	start, n, err := iox.ResolveRange(int64(len(data)), off, length)
	if err != nil {
		return opError(op, key, err)
	}
	src := bytes.NewReader(data[start : start+n])
	written, err := iox.CopyN(ctx, io.NewOffsetWriter(w, start), src, n, make([]byte, 32<<10))
	if err != nil {
		return opError(op, key, err)
	}
	report(ctx, do.Progress(), key, written, n)
	return nil
}

// memReader wraps a SectionReader as an io.ReadCloser; Close is a no-op.
// memReader 把 SectionReader 包装成 io.ReadCloser；Close 是空操作。
type memReader struct {
	*io.SectionReader
}

func (memReader) Close() error { return nil }

// Read implements Storage. The returned stream is bound to the snapshot taken
// at open time.
// Read 实现 Storage。返回的流绑定打开时的快照。
func (m *MemStore) Read(ctx context.Context, key string, opts ...fileserver.ReadOpt) (io.ReadCloser, error) {
	result, err := m.open(ctx, "Read", key, opts...)
	if err != nil {
		return nil, err
	}
	return result.Body, nil
}

// Open returns the content and attributes of the same snapshot.
// Open 返回同一快照的内容与属性。
func (m *MemStore) Open(ctx context.Context, key string, opts ...fileserver.ReadOpt) (*fileserver.OpenResult, error) {
	return m.open(ctx, "Open", key, opts...)
}

func (m *MemStore) open(ctx context.Context, op, key string, opts ...fileserver.ReadOpt) (*fileserver.OpenResult, error) {
	if err := validateEntry(ctx, key); err != nil {
		return nil, opError(op, key, err)
	}
	ro, err := fileserver.NewReadOptions(opts...)
	if err != nil {
		return nil, opError(op, key, err)
	}
	m.mu.Lock()
	obj, ok := m.objects[key]
	m.mu.Unlock()
	if !ok {
		return nil, opError(op, key, fileserver.ErrNotFound)
	}
	data := obj.data
	off, length := ro.Range()
	start, n, err := iox.ResolveRange(int64(len(data)), off, length)
	if err != nil {
		return nil, opError(op, key, err)
	}
	return &fileserver.OpenResult{
		Body: memReader{io.NewSectionReader(bytes.NewReader(data), start, n)},
		Info: fileserver.ObjectInfo{
			Key: key, Size: int64(len(data)), ModTime: obj.modTime,
			ContentType: obj.contentType, Metadata: maps.Clone(obj.metadata),
		},
		Offset: start, Length: n,
	}, nil
}

// Stat implements Storage.
// Stat 实现 Storage。
func (m *MemStore) Stat(ctx context.Context, key string) (*fileserver.ObjectInfo, error) {
	const op = "Stat"
	if err := validateEntry(ctx, key); err != nil {
		return nil, opError(op, key, err)
	}
	m.mu.Lock()
	obj, ok := m.objects[key]
	m.mu.Unlock()
	if !ok {
		return nil, opError(op, key, fileserver.ErrNotFound)
	}
	return &fileserver.ObjectInfo{
		Key:         key,
		Size:        int64(len(obj.data)),
		ModTime:     obj.modTime,
		ContentType: obj.contentType,
		Metadata:    maps.Clone(obj.metadata),
	}, nil
}

// Remove implements Storage. Returns nil when the object does not exist.
// Remove 实现 Storage。对象不存在时返回 nil。
func (m *MemStore) Remove(ctx context.Context, key string) error {
	const op = "Remove"
	if err := validateEntry(ctx, key); err != nil {
		return opError(op, key, err)
	}
	m.mu.Lock()
	delete(m.objects, key)
	m.mu.Unlock()
	return nil
}

func (m *MemStore) snapshot(key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	obj, ok := m.objects[key]
	if !ok {
		return nil, fileserver.ErrNotFound
	}
	return obj.data, nil
}

// readBody reads the whole input. When a length is declared it reads at most
// size+1 bytes, so overlong input is detected without unbounded reads.
// readBody 读取整个输入。声明长度时最多读取 size+1 字节，以在不无界读取的前提下发现超长输入。
func readBody(ctx context.Context, r io.Reader, uo fileserver.UploadOptions) ([]byte, error) {
	size, hasSize := uo.Size()
	src := iox.Reader(ctx, r)
	if hasSize {
		src = io.LimitReader(src, size+1)
	}
	data, err := io.ReadAll(src)
	if err != nil {
		return nil, err
	}
	if hasSize && int64(len(data)) != size {
		return nil, fmt.Errorf("%w: declared %d bytes, got %d", fileserver.ErrSizeMismatch, size, len(data))
	}
	return data, nil
}

func validateEntry(ctx context.Context, key string) error {
	if err := fileserver.ValidateKey(key); err != nil {
		return err
	}
	return ctx.Err()
}

func report(ctx context.Context, p fileserver.Progress, key string, transferred, total int64) {
	if p != nil {
		p.Report(ctx, fileserver.ProgressInfo{Key: key, Transferred: transferred, Total: total})
	}
}

func opError(op, key string, err error) error {
	return &fileserver.Error{Op: op, Key: key, Err: err}
}

// waitSignal 等待信号并带超时，让阻塞相关用例在回归时快速失败而不是挂死。
func waitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("%s was not signalled", what)
	}
}

func TestBlockingReaderBlocksUntilReleased(t *testing.T) {
	b := NewBlockingReader(bytes.NewReader([]byte("payload")))
	defer b.Release() // 任何失败路径都要放行读取协程，避免泄漏

	select {
	case <-b.Started():
		t.Fatal("Started fired before any Read")
	default:
	}

	type result struct {
		n   int
		err error
		got string
	}
	done := make(chan result, 1)
	go func() {
		buf := make([]byte, len("payload"))
		n, err := b.Read(buf)
		done <- result{n, err, string(buf[:n])}
	}()

	waitSignal(t, b.Started(), "Started")

	select {
	case r := <-done:
		t.Fatalf("Read returned before Release: %+v", r)
	case <-time.After(50 * time.Millisecond):
	}

	b.Release()

	select {
	case r := <-done:
		if r.err != nil || r.got != "payload" {
			t.Fatalf("Read result = %+v, want payload with no error", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Read did not return after Release")
	}
}

// TestBlockingReaderReadsTransparentlyAfterRelease 检查解除阻塞之后，每次读取
// 都直接透传底层 Reader，第二次读取不会再等信号。
func TestBlockingReaderReadsTransparentlyAfterRelease(t *testing.T) {
	b := NewBlockingReader(bytes.NewReader([]byte("abcdef")))
	defer b.Release()
	b.Release() // 允许在读取之前就解除阻塞

	buf := make([]byte, 3)
	for i, want := range []string{"abc", "def"} {
		n, err := b.Read(buf)
		if err != nil || string(buf[:n]) != want {
			t.Fatalf("read %d: n=%d err=%v got=%q, want %q", i, n, err, buf[:n], want)
		}
	}
	if _, err := b.Read(buf); !errors.Is(err, io.EOF) {
		t.Fatalf("Read after exhaustion = %v, want io.EOF", err)
	}
	waitSignal(t, b.Started(), "Started")
}

func TestBlockingReaderReleaseIsIdempotent(t *testing.T) {
	b := NewBlockingReader(bytes.NewReader([]byte("x")))
	b.Release()
	b.Release()
	b.Release()

	buf := make([]byte, 1)
	if n, err := b.Read(buf); err != nil || string(buf[:n]) != "x" {
		t.Fatalf("Read = %d, %v, want x with no error", n, err)
	}
}

// TestTrackedReaderDetectsClose 让契约套件里“Upload 不关闭输入”的断言有意义：
// 那条断言只检查 Closed() 是否为假，若 Close 本身不生效，它会无条件通过。
func TestTrackedReaderDetectsClose(t *testing.T) {
	tr := &TrackedReader{Reader: bytes.NewReader([]byte("data"))}
	if tr.Closed() {
		t.Fatal("a fresh TrackedReader already reports closed")
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(tr, buf); err != nil || string(buf) != "data" {
		t.Fatalf("Read = %q, %v, want data", buf, err)
	}
	if tr.Closed() {
		t.Fatal("reading the input marked it closed")
	}
	if err := tr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !tr.Closed() {
		t.Fatal("Close was not recorded")
	}
	if err := tr.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// TestTrackedReaderConcurrentCloseAndInspect 检查记录位在并发读写下没有数据竞争。
func TestTrackedReaderConcurrentCloseAndInspect(t *testing.T) {
	tr := &TrackedReader{Reader: bytes.NewReader([]byte("x"))}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				_ = tr.Closed()
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = tr.Close()
	}()
	wg.Wait()
	if !tr.Closed() {
		t.Fatal("the close was lost under concurrent access")
	}
}

// TestBlockingReaderReleaseConcurrentWithRead 检查 Release 与 Read 并发时
// （race 模式下）没有数据竞争，且读取总能完成。
func TestBlockingReaderReleaseConcurrentWithRead(t *testing.T) {
	for range 50 {
		b := NewBlockingReader(bytes.NewReader([]byte("x")))
		done := make(chan struct{})
		go func() {
			defer close(done)
			buf := make([]byte, 1)
			if _, err := b.Read(buf); err != nil && !errors.Is(err, io.EOF) {
				t.Errorf("Read: %v", err)
			}
		}()
		waitSignal(t, b.Started(), "Started")
		b.Release()
		waitSignal(t, done, "the reader goroutine to finish")
	}
}

type storageFactory func(*testing.T) fileserver.Storage

type storageCase struct {
	name string
	run  func(t *testing.T, s fileserver.Storage, supportsMetadata bool)
}

func storageCases() []storageCase {
	return []storageCase{
		{"round trip preserves bytes", caseRoundTrip},
		{"empty object is a valid zero-byte input", caseEmptyObject},
		{"overwrite replaces the whole object", caseOverwrite},
		{"exact declared size is accepted", caseExactSize},
		{"short input with declared size fails before publish", caseShortInput},
		{"long input with declared size fails before publish", caseLongInput},
		{"failing reader keeps the previous object", caseFailingReader},
		{"content type and metadata are persisted or rejected", caseContentTypeAndMetadata},
		{"if-not-exists creates once and then conflicts", caseIfNotExists},
		{"concurrent if-not-exists writers: exactly one wins", caseIfNotExistsRace},
		{"invalid keys are rejected by every method", caseInvalidKeys},
		{"invalid arguments and options are rejected", caseInvalidArguments},
		{"missing objects report not found", caseMissing},
		{"remove is idempotent", caseRemoveIdempotent},
		{"read streams content and close succeeds", caseReadStream},
		{"read range boundaries follow the contract", caseReadRange},
		{"download writes bytes at their object offsets", caseDownloadOffsets},
		{"empty download range writes nothing", caseDownloadEmptyRange},
		{"upload does not close the reader", caseUploadDoesNotClose},
		{"canceled context returns the context error", caseCanceledContext},
		{"cancel during upload keeps the previous object", caseCancelDuringUpload},
		{"progress reports the final transferred bytes", caseProgress},
		{"stat reports key, size and optional fields honestly", caseStatFields},
		{"a key that is only a prefix is not an object", casePrefixIsNotObject},
	}
}

func caseRoundTrip(t *testing.T, s fileserver.Storage, _ bool) {
	data := []byte("hello, fileserver")
	mustPut(t, s, "a/b.txt", data)

	info, err := s.Stat(t.Context(), "a/b.txt")
	requireNoErr(t, err, "Stat")
	if info.Key != "a/b.txt" || info.Size != int64(len(data)) {
		t.Fatalf("Stat = %+v, want key a/b.txt and size %d", info, len(data))
	}
	got, err := readAll(t, s, "a/b.txt")
	requireNoErr(t, err, "Read")
	requireContent(t, got, data, "Read")

	got, err = download(t, s, "a/b.txt")
	requireNoErr(t, err, "Download")
	requireContent(t, got, data, "Download")
}

func caseEmptyObject(t *testing.T, s fileserver.Storage, _ bool) {
	mustPut(t, s, "empty", nil)
	mustPut(t, s, "empty-declared", []byte{}, fileserver.WithSize(0))

	for _, key := range []string{"empty", "empty-declared"} {
		info, err := s.Stat(t.Context(), key)
		requireNoErr(t, err, "Stat "+key)
		if info.Size != 0 {
			t.Fatalf("Stat(%q).Size = %d, want 0", key, info.Size)
		}
		got, err := readAll(t, s, key)
		requireNoErr(t, err, "Read "+key)
		requireContent(t, got, nil, "Read "+key)
	}
}

func caseOverwrite(t *testing.T, s fileserver.Storage, _ bool) {
	mustPut(t, s, "k", []byte("a much longer first version"))
	mustPut(t, s, "k", []byte("short"))

	got, err := readAll(t, s, "k")
	requireNoErr(t, err, "Read")
	requireContent(t, got, []byte("short"), "Read after overwrite")
}

func caseExactSize(t *testing.T, s fileserver.Storage, _ bool) {
	data := bytes.Repeat([]byte("x"), 70000)
	mustPut(t, s, "exact", data, fileserver.WithSize(int64(len(data))))

	got, err := readAll(t, s, "exact")
	requireNoErr(t, err, "Read")
	requireContent(t, got, data, "Read")
}

func caseShortInput(t *testing.T, s fileserver.Storage, _ bool) {
	old := []byte("old-content")
	mustPut(t, s, "k", old)

	err := put(t, s, "k", []byte("short"), fileserver.WithSize(int64(len(old))))
	requireErr(t, err, fileserver.ErrSizeMismatch)
	requireContentAt(t, s, "k", old)

	err = put(t, s, "fresh", []byte("abc"), fileserver.WithSize(10))
	requireErr(t, err, fileserver.ErrSizeMismatch)
	requireMissing(t, s, "fresh")
}

func caseLongInput(t *testing.T, s fileserver.Storage, _ bool) {
	old := []byte("old-content")
	mustPut(t, s, "k", old)

	err := put(t, s, "k", []byte("much longer than declared"), fileserver.WithSize(3))
	requireErr(t, err, fileserver.ErrSizeMismatch)
	requireContentAt(t, s, "k", old)

	err = put(t, s, "zero", []byte("x"), fileserver.WithSize(0))
	requireErr(t, err, fileserver.ErrSizeMismatch)
	requireMissing(t, s, "zero")
}

func caseFailingReader(t *testing.T, s fileserver.Storage, _ bool) {
	old := []byte("previous version")
	mustPut(t, s, "k", old)

	boom := errors.New("injected reader failure")
	reader := FailAfter(bytes.NewReader([]byte("new version that fails halfway")), 8, boom)
	err := s.Upload(t.Context(), "k", reader)
	requireErr(t, err, boom)
	requireContentAt(t, s, "k", old)

	reader = FailAfter(bytes.NewReader([]byte("never published")), 4, boom)
	requireErr(t, s.Upload(t.Context(), "fresh", reader), boom)
	requireMissing(t, s, "fresh")
}

func caseContentTypeAndMetadata(t *testing.T, s fileserver.Storage, supportsMetadata bool) {
	data := []byte("payload")

	if supportsMetadata {
		mustPut(t, s, "ct", data, fileserver.WithContentType("text/plain; charset=utf-8"))
		info, err := s.Stat(t.Context(), "ct")
		requireNoErr(t, err, "Stat")
		if info.ContentType != "text/plain; charset=utf-8" {
			t.Fatalf("ContentType = %q, want text/plain; charset=utf-8", info.ContentType)
		}
	} else {
		err := put(t, s, "ct", data, fileserver.WithContentType("text/plain"))
		requireErr(t, err, fileserver.ErrUnsupported)
		requireMissing(t, s, "ct")
	}

	if supportsMetadata {
		mustPut(t, s, "md", data, fileserver.WithMetadata(map[string]string{"Color": "red"}))
		info, err := s.Stat(t.Context(), "md")
		requireNoErr(t, err, "Stat")
		if len(info.Metadata) != 1 || info.Metadata["color"] != "red" {
			t.Fatalf("Metadata = %v, want map[color:red]", info.Metadata)
		}
	} else {
		err := put(t, s, "md", data, fileserver.WithMetadata(map[string]string{"color": "red"}))
		requireErr(t, err, fileserver.ErrUnsupported)
		requireMissing(t, s, "md")
	}
}

func caseIfNotExists(t *testing.T, s fileserver.Storage, _ bool) {
	mustPut(t, s, "once", []byte("first"), fileserver.WithIfNotExists())

	err := put(t, s, "once", []byte("second"), fileserver.WithIfNotExists())
	requireErr(t, err, fileserver.ErrConflict)
	requireContentAt(t, s, "once", []byte("first"))
}

func caseIfNotExistsRace(t *testing.T, s fileserver.Storage, _ bool) {
	const writers = 8
	payloads := make([][]byte, writers)
	for i := range payloads {
		payloads[i] = bytes.Repeat([]byte{byte('a' + i)}, 256<<10)
	}

	errs := make([]error, writers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs[i] = s.Upload(t.Context(), "race", bytes.NewReader(payloads[i]), fileserver.WithIfNotExists())
		}()
	}
	close(start)
	wg.Wait()

	winner := -1
	for i, err := range errs {
		switch {
		case err == nil:
			if winner >= 0 {
				t.Fatalf("two writers succeeded (%d and %d)", winner, i)
			}
			winner = i
		case errors.Is(err, fileserver.ErrConflict):
		default:
			t.Fatalf("writer %d: unexpected error %v", i, err)
		}
	}
	if winner < 0 {
		t.Fatal("no writer succeeded")
	}
	got, err := readAll(t, s, "race")
	requireNoErr(t, err, "Read")
	requireContent(t, got, payloads[winner], "object after race")
}

func caseInvalidKeys(t *testing.T, s fileserver.Storage, _ bool) {
	keys := []string{
		"", "/a", "a/", "a//b", "a/./b", "a/../b", "..", ".", `a\b`, "a:b",
		"a*b", "a?b", `a"b`, "a<b", "a>b", "a|b",
		"dir/CON", "dir/nul.txt", "dir/trailing.", "dir/trailing ",
		"a\x00b", "a\x7fb", "\xff", strings.Repeat("k", 1025),
		"dir/" + strings.Repeat("n", 256), "s//x",
	}
	ctx := t.Context()
	for _, key := range keys {
		err := put(t, s, key, []byte("data"))
		requireErr(t, err, fileserver.ErrInvalidKey)
		_, err = s.Stat(ctx, key)
		requireErr(t, err, fileserver.ErrInvalidKey)
		_, err = readAll(t, s, key)
		requireErr(t, err, fileserver.ErrInvalidKey)
		_, err = download(t, s, key)
		requireErr(t, err, fileserver.ErrInvalidKey)
		requireErr(t, s.Remove(ctx, key), fileserver.ErrInvalidKey)
	}
}

func caseInvalidArguments(t *testing.T, s fileserver.Storage, _ bool) {
	mustPut(t, s, "present", []byte("0123456789"))
	ctx := t.Context()

	requireErr(t, put(t, s, "present", []byte("x"), fileserver.WithSize(-1)), fileserver.ErrInvalidArgument)
	requireErr(t, put(t, s, "present", []byte("x"), fileserver.WithMetadata(map[string]string{"": "v"})), fileserver.ErrInvalidArgument)
	_, err := download(t, s, "present", fileserver.WithRange(-1, 2))
	requireErr(t, err, fileserver.ErrInvalidArgument)
	_, err = readAll(t, s, "present", fileserver.WithRange(0, -2))
	requireErr(t, err, fileserver.ErrInvalidArgument)
	requireErr(t, s.Upload(ctx, "present", nil), fileserver.ErrInvalidArgument)
	requireErr(t, s.Download(ctx, "present", nil), fileserver.ErrInvalidArgument)
}

func caseMissing(t *testing.T, s fileserver.Storage, _ bool) {
	requireMissing(t, s, "nope")
	_, err := readAll(t, s, "nope")
	requireErr(t, err, fileserver.ErrNotFound)
	_, err = download(t, s, "nope")
	requireErr(t, err, fileserver.ErrNotFound)
}

func caseRemoveIdempotent(t *testing.T, s fileserver.Storage, _ bool) {
	ctx := t.Context()
	requireNoErr(t, s.Remove(ctx, "never-existed"), "Remove of missing object")

	mustPut(t, s, "r", []byte("data"))
	requireNoErr(t, s.Remove(ctx, "r"), "Remove")
	requireMissing(t, s, "r")
	requireNoErr(t, s.Remove(ctx, "r"), "second Remove")
}

func caseReadStream(t *testing.T, s fileserver.Storage, _ bool) {
	mustPut(t, s, "stream", []byte("hello world"))
	rc, err := s.Read(t.Context(), "stream")
	requireNoErr(t, err, "Read")

	head := make([]byte, 5)
	_, err = io.ReadFull(rc, head)
	requireNoErr(t, err, "ReadFull")
	requireContent(t, head, []byte("hello"), "first part")
	rest, err := io.ReadAll(rc)
	requireNoErr(t, err, "ReadAll")
	requireContent(t, rest, []byte(" world"), "rest")
	requireNoErr(t, rc.Close(), "Close")
}

func caseReadRange(t *testing.T, s fileserver.Storage, _ bool) {
	mustPut(t, s, "range", []byte("0123456789"))
	tests := []struct {
		off, length int64
		want        string
	}{
		{2, 3, "234"},
		{8, -1, "89"},
		{8, 100, "89"},
		{0, -1, "0123456789"},
		{0, 0, ""},
		{10, 0, ""},
		{10, -1, ""},
	}
	for _, tt := range tests {
		got, err := readAll(t, s, "range", fileserver.WithRange(tt.off, tt.length))
		requireNoErr(t, err, "Read range")
		requireContent(t, got, []byte(tt.want), "Read range")
	}
	_, err := readAll(t, s, "range", fileserver.WithRange(11, -1))
	requireErr(t, err, fileserver.ErrInvalidArgument)
}

func caseDownloadOffsets(t *testing.T, s fileserver.Storage, _ bool) {
	mustPut(t, s, "dl", []byte("0123456789"))

	var buf BufferAt
	requireNoErr(t, s.Download(t.Context(), "dl", &buf, fileserver.WithRange(3, 4)), "Download range")
	got := buf.Bytes()
	if len(got) < 7 || string(got[3:7]) != "3456" {
		t.Fatalf("range download wrote %q, want bytes 3..6 to be \"3456\"", got)
	}
}

func caseDownloadEmptyRange(t *testing.T, s fileserver.Storage, _ bool) {
	mustPut(t, s, "dl", []byte("0123456789"))
	got, err := download(t, s, "dl", fileserver.WithRange(10, -1))
	requireNoErr(t, err, "Download at end")
	requireContent(t, got, nil, "Download at end")
}

func caseUploadDoesNotClose(t *testing.T, s fileserver.Storage, _ bool) {
	tracked := &TrackedReader{Reader: bytes.NewReader([]byte("data"))}
	requireNoErr(t, s.Upload(t.Context(), "k", tracked), "Upload")
	if tracked.Closed() {
		t.Fatal("Upload closed the reader; the caller owns it")
	}
}

func caseCanceledContext(t *testing.T, s fileserver.Storage, _ bool) {
	mustPut(t, s, "present", []byte("data"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	requireErr(t, s.Upload(ctx, "fresh", bytes.NewReader([]byte("x"))), context.Canceled)
	requireErr(t, s.Download(ctx, "present", &BufferAt{}), context.Canceled)
	_, err := s.Read(ctx, "present")
	requireErr(t, err, context.Canceled)
	_, err = s.Stat(ctx, "present")
	requireErr(t, err, context.Canceled)
	requireErr(t, s.Remove(ctx, "present"), context.Canceled)
	requireMissing(t, s, "fresh")
}

func caseCancelDuringUpload(t *testing.T, s fileserver.Storage, _ bool) {
	old := []byte("keep me")
	mustPut(t, s, "k", old)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reader := &CancelAfterReader{R: bytes.NewReader(bytes.Repeat([]byte("n"), 1<<20)), Cancel: cancel}
	err := s.Upload(ctx, "k", reader)
	requireErr(t, err, context.Canceled)
	requireContentAt(t, s, "k", old)
}

func caseProgress(t *testing.T, s fileserver.Storage, _ bool) {
	data := bytes.Repeat([]byte("p"), 300000)
	var up ProgressRecorder
	mustPut(t, s, "pg", data, fileserver.WithProgress(&up))
	requireProgress(t, up.Reports(), "pg", int64(len(data)), "Upload")

	var down ProgressRecorder
	var buf BufferAt
	requireNoErr(t, s.Download(t.Context(), "pg", &buf, fileserver.WithProgress(&down)), "Download")
	requireProgress(t, down.Reports(), "pg", int64(len(data)), "Download")
}

func caseStatFields(t *testing.T, s fileserver.Storage, supportsMetadata bool) {
	mustPut(t, s, "plain", []byte("12345"))
	info, err := s.Stat(t.Context(), "plain")
	requireNoErr(t, err, "Stat")
	if info.Key != "plain" || info.Size != 5 {
		t.Fatalf("Stat = %+v, want key plain and size 5", info)
	}
	if info.ModTime.IsZero() {
		t.Fatal("missing modification time")
	}
	if !supportsMetadata && info.ContentType != "" {
		t.Fatalf("ContentType = %q for an object without content type", info.ContentType)
	}
	if !supportsMetadata && info.Metadata != nil {
		t.Fatalf("Metadata = %v, want nil when unsupported", info.Metadata)
	}
	if info.ETag != "" {
		t.Fatalf("ETag = %q for a backend without ETag support", info.ETag)
	}
}

func casePrefixIsNotObject(t *testing.T, s fileserver.Storage, _ bool) {
	data := []byte("inside")
	mustPut(t, s, "dir/file", data)

	requireMissing(t, s, "dir")
	_, err := readAll(t, s, "dir")
	requireErr(t, err, fileserver.ErrNotFound)
	_, err = download(t, s, "dir")
	requireErr(t, err, fileserver.ErrNotFound)
	requireNoErr(t, s.Remove(t.Context(), "dir"), "Remove of prefix")

	got, err := readAll(t, s, "dir/file")
	requireNoErr(t, err, "Read child")
	requireContent(t, got, data, "child after prefix Remove")
}

// ---- Shared helpers ---- | ---- 共享辅助函数 ----

func put(t *testing.T, s fileserver.Storage, key string, data []byte, opts ...fileserver.UploadOpt) error {
	t.Helper()
	return s.Upload(t.Context(), key, bytes.NewReader(data), opts...)
}

func mustPut(t *testing.T, s fileserver.Storage, key string, data []byte, opts ...fileserver.UploadOpt) {
	t.Helper()
	if err := put(t, s, key, data, opts...); err != nil {
		t.Fatalf("Upload(%q): %v", key, err)
	}
}

func readAll(t *testing.T, s fileserver.Storage, key string, opts ...fileserver.ReadOpt) ([]byte, error) {
	t.Helper()
	rc, err := s.Read(t.Context(), key, opts...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	return io.ReadAll(rc)
}

func download(t *testing.T, s fileserver.Storage, key string, opts ...fileserver.DownloadOpt) ([]byte, error) {
	t.Helper()
	var buf BufferAt
	err := s.Download(t.Context(), key, &buf, opts...)
	return buf.Bytes(), err
}

func requireContentAt(t *testing.T, s fileserver.Storage, key string, want []byte) {
	t.Helper()
	got, err := readAll(t, s, key)
	requireNoErr(t, err, "Read "+key)
	requireContent(t, got, want, "content of "+key)
}

func requireMissing(t *testing.T, s fileserver.Storage, key string) {
	t.Helper()
	if _, err := s.Stat(t.Context(), key); !errors.Is(err, fileserver.ErrNotFound) {
		t.Fatalf("Stat(%q) = %v, want ErrNotFound", key, err)
	}
}

func requireNoErr(t *testing.T, err error, what string) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: unexpected error: %v", what, err)
	}
}

func requireErr(t *testing.T, err, target error) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("error = %v, want errors.Is(err, %v)", err, target)
	}
}

func requireContent(t *testing.T, got, want []byte, what string) {
	t.Helper()
	if !bytes.Equal(got, want) {
		t.Fatalf("%s: got %q (%d bytes), want %q (%d bytes)", what, got, len(got), want, len(want))
	}
}

func requireProgress(t *testing.T, reports []fileserver.ProgressInfo, key string, want int64, what string) {
	t.Helper()
	if len(reports) == 0 {
		t.Fatalf("%s: no progress reported", what)
	}
	var prev int64
	for i, p := range reports {
		if p.Key != key {
			t.Fatalf("%s: report %d has key %q, want %q", what, i, p.Key, key)
		}
		if p.Transferred < prev || p.Transferred > want {
			t.Fatalf("%s: report %d transferred %d (previous %d, total %d): not monotonic or out of range", what, i, p.Transferred, prev, want)
		}
		prev = p.Transferred
	}
	last := reports[len(reports)-1]
	if last.Transferred != want || last.Total != want {
		t.Fatalf("%s: final report = %+v, want transferred and total %d", what, last, want)
	}
}

// runOpenSuite verifies the optional Opener's ranges, attributes and version
// stability after opening. The factory must return a Storage that implements
// Opener.
// runOpenSuite 验证可选 Opener 的范围、属性和打开后版本稳定性。工厂必须返回实现 Opener 的 Storage。
func runOpenSuite(t *testing.T, factory storageFactory) {
	t.Helper()
	t.Run("open keeps content and attributes on the opened version", func(t *testing.T) {
		s := factory(t)
		mustPut(t, s, "k", []byte("old-version"))
		opener, ok := s.(fileserver.Opener)
		if !ok {
			t.Fatal("storage does not implement Opener")
		}
		r, err := opener.Open(t.Context(), "k")
		requireNoErr(t, err, "Open")
		t.Cleanup(func() { _ = r.Body.Close() })
		mustPut(t, s, "k", []byte("new"))
		requireNoErr(t, s.Remove(t.Context(), "k"), "Remove")
		data, err := io.ReadAll(r.Body)
		requireNoErr(t, err, "Read")
		if string(data) != "old-version" || r.Info.Key != "k" || r.Info.Size != 11 || r.Offset != 0 || r.Length != 11 {
			t.Fatalf("opened view changed: result=%+v body=%q", r, data)
		}
	})
	t.Run("open reports total size separately from range length", func(t *testing.T) {
		s := factory(t)
		mustPut(t, s, "k", []byte("0123456789"))
		opener := s.(fileserver.Opener)
		for _, tc := range []struct {
			off, length int64
			want        string
		}{
			{2, 3, "234"}, {8, 100, "89"}, {10, -1, ""}, {3, 0, ""},
		} {
			r, err := opener.Open(t.Context(), "k", fileserver.WithRange(tc.off, tc.length))
			requireNoErr(t, err, "Open")
			data, err := io.ReadAll(r.Body)
			requireNoErr(t, err, "Read")
			requireNoErr(t, r.Body.Close(), "Close")
			if string(data) != tc.want || r.Info.Size != 10 || r.Offset != tc.off || r.Length != int64(len(tc.want)) {
				t.Fatalf("range (%d,%d): result=%+v body=%q", tc.off, tc.length, r, data)
			}
		}
		if _, err := opener.Open(t.Context(), "k", fileserver.WithRange(11, 1)); !errors.Is(err, fileserver.ErrInvalidArgument) {
			t.Fatalf("out of bounds error = %v", err)
		}
		if _, err := opener.Open(t.Context(), "missing"); !errors.Is(err, fileserver.ErrNotFound) {
			t.Fatalf("missing error = %v", err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := opener.Open(ctx, "k"); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled error = %v", err)
		}
	})
	t.Run("empty object is a valid view", func(t *testing.T) {
		s := factory(t)
		requireNoErr(t, s.Upload(t.Context(), "empty", strings.NewReader("")), "Upload")
		r, err := s.(fileserver.Opener).Open(t.Context(), "empty")
		requireNoErr(t, err, "Open")
		defer r.Body.Close()
		data, err := io.ReadAll(r.Body)
		requireNoErr(t, err, "Read")
		if len(data) != 0 || r.Info.Size != 0 || r.Length != 0 || r.Offset != 0 {
			t.Fatalf("empty result=%+v body=%q", r, data)
		}
	})
}

// FailAfter returns a reader that yields the first n bytes of r normally and
// then returns err. Used to simulate an input that fails midway.
// FailAfter 返回一个读取器：先正常产出 r 的前 n 字节，随后返回 err。
// 用于模拟输入中途失败。
func FailAfter(r io.Reader, n int64, err error) io.Reader {
	return &failingReader{r: r, remaining: n, err: err}
}

type failingReader struct {
	r         io.Reader
	remaining int64
	err       error
}

// Read yields bytes until the limit, then reports the failure | Read 先正常产出字节，到达上限后返回错误.
func (f *failingReader) Read(p []byte) (int, error) {
	if f.remaining <= 0 {
		return 0, f.err
	}
	if int64(len(p)) > f.remaining {
		p = p[:f.remaining]
	}
	n, err := f.r.Read(p)
	f.remaining -= int64(n)
	return n, err
}

// BlockingReader signals Started on the first Read and blocks until Release
// is called; afterwards it reads the underlying Reader transparently. Used to
// build "call in progress" concurrency scenarios. The test must guarantee
// Release is called, otherwise the blocked Read never returns.
// BlockingReader 在第一次 Read 时发出 Started 信号并阻塞，直到 Release 被调用；
// 之后透明地读取底层 Reader。用于构造"调用正在进行中"的并发场景。
// 测试必须保证 Release 被调用，否则阻塞的 Read 永不返回。
type BlockingReader struct {
	r         io.Reader
	started   chan struct{}
	release   chan struct{}
	startOnce sync.Once
	relOnce   sync.Once
}

// NewBlockingReader wraps r.
// NewBlockingReader 包装 r。
func NewBlockingReader(r io.Reader) *BlockingReader {
	return &BlockingReader{r: r, started: make(chan struct{}), release: make(chan struct{})}
}

// Started is closed when the first Read begins.
// Started 在第一次 Read 开始时关闭。
func (b *BlockingReader) Started() <-chan struct{} { return b.started }

// Release unblocks; it may be called multiple times.
// Release 解除阻塞，可以多次调用。
func (b *BlockingReader) Release() {
	b.relOnce.Do(func() { close(b.release) })
}

// Read implements io.Reader.
// Read 实现 io.Reader。
func (b *BlockingReader) Read(p []byte) (int, error) {
	b.startOnce.Do(func() { close(b.started) })
	<-b.release
	return b.r.Read(p)
}

// TrackedReader records whether it has been Close-d, to verify that Upload
// does not close its input.
// TrackedReader 记录是否被 Close，用于验证 Upload 不关闭输入。
type TrackedReader struct {
	io.Reader
	mu     sync.Mutex
	closed bool
}

// Close records the close event.
// Close 记录关闭事件。
func (t *TrackedReader) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	return nil
}

// Closed reports whether Close has been called.
// Closed 报告 Close 是否被调用过。
func (t *TrackedReader) Closed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed
}

// CancelAfterReader calls cancel after the first Read returns data, to
// simulate cancellation during a read.
// CancelAfterReader 在第一次 Read 返回数据后调用 cancel，用于模拟读取过程中取消。
type CancelAfterReader struct {
	// R is the underlying reader | 底层读取器。
	R io.Reader
	// Cancel is invoked after the first successful read | 第一次读到数据后调用。
	Cancel context.CancelFunc
	once   sync.Once
}

// Read implements io.Reader.
// Read 实现 io.Reader。
func (c *CancelAfterReader) Read(p []byte) (int, error) {
	n, err := c.R.Read(p)
	if n > 0 {
		c.once.Do(c.Cancel)
	}
	return n, err
}

// BufferAt is an in-memory io.WriterAt for collecting Download output. The
// zero value is usable.
// BufferAt 是内存中的 io.WriterAt，用于收集 Download 的输出。零值可用。
type BufferAt struct {
	mu  sync.Mutex
	buf []byte
}

// WriteAt implements io.WriterAt; a write past the current length grows the
// buffer and the hole is zero-filled.
// WriteAt 实现 io.WriterAt，超出当前长度的部分会扩展缓冲区，空洞填零。
func (b *BufferAt) WriteAt(p []byte, off int64) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	end := int(off) + len(p)
	if end > len(b.buf) {
		grown := make([]byte, end)
		copy(grown, b.buf)
		b.buf = grown
	}
	return copy(b.buf[off:], p), nil
}

// Bytes returns a copy of what has been written.
// Bytes 返回已写入内容的副本。
func (b *BufferAt) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.buf)
}

// ProgressRecorder records every progress notification; safe for concurrent
// use.
// ProgressRecorder 记录所有进度通知，可安全并发使用。
type ProgressRecorder struct {
	mu      sync.Mutex
	reports []fileserver.ProgressInfo
}

// Report implements fileserver.Progress.
// Report 实现 fileserver.Progress。
func (r *ProgressRecorder) Report(_ context.Context, p fileserver.ProgressInfo) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reports = append(r.reports, p)
}

// Reports returns a copy of the recorded notifications.
// Reports 返回已记录通知的副本。
func (r *ProgressRecorder) Reports() []fileserver.ProgressInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]fileserver.ProgressInfo, len(r.reports))
	copy(out, r.reports)
	return out
}
