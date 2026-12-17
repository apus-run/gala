package filestore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apus-run/gala/components/fileserver"
)

func newStore(t *testing.T, opts ...Option) *Store {
	t.Helper()
	s, err := New(t.TempDir(), opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestNewRejectsBadRoots(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "plain-file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := New(filepath.Join(dir, "missing")); err == nil {
		t.Error("New accepted a missing root; it must not create directories")
	} else if strings.Contains(err.Error(), dir) {
		t.Errorf("error %q leaks the absolute path", err)
	}
	if _, err := New(file); err == nil {
		t.Error("New accepted a regular file as root")
	} else if !strings.Contains(err.Error(), "root is not a directory") {
		t.Errorf("New(file) error = %q, want the root-is-not-a-directory error", err)
	}
}

func TestNewRejectsSymlinkedInternalDirectories(t *testing.T) {
	for _, dir := range []string{dataDirName, tempDirName} {
		t.Run(dir, func(t *testing.T) {
			root := t.TempDir()
			if err := os.Mkdir(filepath.Join(root, "real"), 0o755); err != nil {
				t.Fatal(err)
			}
			if dir == tempDirName {
				if err := os.Mkdir(filepath.Join(root, dataDirName), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink("real", filepath.Join(root, dir)); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			if _, err := New(root); err == nil {
				t.Fatalf("New accepted %s as a symbolic link", dir)
			}
		})
	}
}

func TestNewValidatesOptions(t *testing.T) {
	dir := t.TempDir()
	bad := []Option{
		WithDurability(Durability(42)),
		WithFileMode(0o10644),
		WithDirMode(0o1000 | 0o755),
		WithMaxObjectSize(-1),
		WithBufferSize(0),
		WithBufferSize(maxBufferSize + 1),
	}
	for i, opt := range bad {
		if _, err := New(dir, opt); !errors.Is(err, fileserver.ErrInvalidArgument) {
			t.Errorf("option %d: New error = %v, want ErrInvalidArgument", i, err)
		}
	}
}

func TestNewAcceptsNilOption(t *testing.T) {
	s, err := New(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("New with nil option: %v", err)
	}
	_ = s.Close()
}

func TestCloseSemantics(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if err := s.Upload(ctx, "k", bytes.NewReader([]byte("data"))); err != nil {
		t.Fatal(err)
	}
	rc, err := s.Read(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := s.Upload(ctx, "k2", bytes.NewReader([]byte("x"))); !errors.Is(err, ErrClosed) {
		t.Fatalf("Upload after Close = %v, want ErrClosed", err)
	}
	if _, err := s.Stat(ctx, "k"); !errors.Is(err, ErrClosed) {
		t.Fatalf("Stat after Close = %v, want ErrClosed", err)
	}

	// 已打开的流不属于 Store 的方法调用，可以读完并关闭。
	data := make([]byte, 4)
	if _, err := rc.Read(data); err != nil || string(data) != "data" {
		t.Fatalf("stream opened before Close: %q, %v", data, err)
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("closing stream: %v", err)
	}
}

func TestCloseWaitsForInFlightUpload(t *testing.T) {
	s := newStore(t)
	blocking := NewBlockingReader(bytes.NewReader([]byte("in flight")))
	uploaded := make(chan error, 1)
	go func() {
		uploaded <- s.Upload(context.Background(), "k", blocking)
	}()
	<-blocking.Started()

	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	select {
	case <-closed:
		t.Fatal("Close returned while an upload was in flight")
	case <-time.After(50 * time.Millisecond):
	}

	blocking.Release()
	if err := <-uploaded; err != nil {
		t.Fatalf("in-flight upload: %v", err)
	}
	if err := <-closed; err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestConcurrentWritersNeverMixContent(t *testing.T) {
	s := newStore(t)
	const writers = 6
	payloads := make([][]byte, writers)
	for i := range payloads {
		payloads[i] = bytes.Repeat([]byte{byte('A' + i)}, 1<<20)
	}
	var wg sync.WaitGroup
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Upload(context.Background(), "same", bytes.NewReader(payloads[i])); err != nil {
				t.Errorf("writer %d: %v", i, err)
			}
		}()
	}
	wg.Wait()

	var buf BufferAt
	if err := s.Download(context.Background(), "same", &buf); err != nil {
		t.Fatal(err)
	}
	got := buf.Bytes()
	for _, p := range payloads {
		if bytes.Equal(got, p) {
			return
		}
	}
	t.Fatalf("object is not equal to any single writer's payload (%d bytes)", len(got))
}

func TestCleanupTempKeepsRecentEntries(t *testing.T) {
	s := newStore(t)
	recent := filepath.Join(s.root.Name(), tempDirName, uploadPrefix+"recent")
	if err := os.WriteFile(recent, []byte("in progress"), 0o600); err != nil {
		t.Fatal(err)
	}
	removed, err := s.CleanupTemp(context.Background(), 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 0 {
		t.Fatalf("CleanupTemp removed %d recent entries", removed)
	}
	if _, err := os.Stat(recent); err != nil {
		t.Fatalf("recent temporary file was removed: %v", err)
	}
}

// TestUploadProgressCallbackRunsOutsideStoreLock pins the Progress contract:
// callbacks must not run while the store holds its read lock. A callback that
// closes the store used to deadlock against Close's write lock.
func TestUploadProgressCallbackRunsOutsideStoreLock(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	finished := make(chan error, 1)
	go func() {
		finished <- s.Upload(context.Background(), "k", bytes.NewReader([]byte("data")),
			fileserver.WithProgress(fileserver.ProgressFunc(func(context.Context, fileserver.ProgressInfo) {
				closed <- s.Close()
			})))
	}()

	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close in progress callback: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("progress callback deadlocked with Store lock")
	}
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("Upload: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Upload did not return after progress callback")
	}
}

// TestDownloadProgressCallbackRunsOutsideStoreLock is the Download counterpart
// of the test above.
func TestDownloadProgressCallbackRunsOutsideStoreLock(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Upload(context.Background(), "k", bytes.NewReader([]byte("data"))); err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	finished := make(chan error, 1)
	go func() {
		finished <- s.Download(context.Background(), "k", &BufferAt{},
			fileserver.WithProgress(fileserver.ProgressFunc(func(context.Context, fileserver.ProgressInfo) {
				closed <- s.Close()
			})))
	}()

	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close in progress callback: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("progress callback deadlocked with Store lock")
	}
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("Download: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Download did not return after progress callback")
	}
}

type readCountingReader struct {
	r     io.Reader
	reads int
}

func (r *readCountingReader) Read(p []byte) (int, error) {
	r.reads++
	return r.r.Read(p)
}

// TestIfNotExistsUnsupportedBeforeReading pins the "unsupported options fail
// before consuming the input" contract on filesystems without hard links.
func TestIfNotExistsUnsupportedBeforeReading(t *testing.T) {
	s := newStore(t)
	s.links = linkUnsupported
	r := &readCountingReader{r: bytes.NewReader([]byte("data"))}
	err := s.Upload(context.Background(), "k", r, fileserver.WithIfNotExists())
	if !errors.Is(err, fileserver.ErrUnsupported) {
		t.Fatalf("Upload error = %v, want ErrUnsupported", err)
	}
	if r.reads != 0 {
		t.Fatalf("Upload read the input %d time(s) before rejecting the option", r.reads)
	}
	if _, err := s.Stat(context.Background(), "k"); !errors.Is(err, fileserver.ErrNotFound) {
		t.Fatalf("object was created: %v", err)
	}
}

func TestIfNotExistsChecksAtPublish(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	slow := NewBlockingReader(strings.NewReader("slow"))
	defer slow.Release()
	result := make(chan error, 1)
	go func() {
		result <- s.Upload(ctx, "k", slow, fileserver.WithIfNotExists())
	}()
	select {
	case <-slow.Started():
	case err := <-result:
		t.Fatalf("conditional upload ended before reading: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("conditional upload did not start")
	}

	// Another writer publishes after the conditional upload has started.
	if err := s.Upload(ctx, "k", strings.NewReader("first")); err != nil {
		t.Fatal(err)
	}
	slow.Release()
	if err := <-result; !errors.Is(err, fileserver.ErrConflict) {
		t.Fatalf("late publish: %v, want conflict", err)
	}
	var dst BufferAt
	if err := s.Download(ctx, "k", &dst); err != nil || string(dst.Bytes()) != "first" {
		t.Fatalf("winning version = %q, err = %v", dst.Bytes(), err)
	}
}

func TestIfNotExistsDeniedBeforeReading(t *testing.T) {
	s := newStore(t)
	s.links = linkDenied
	r := &readCountingReader{r: bytes.NewReader([]byte("data"))}
	err := s.Upload(context.Background(), "k", r, fileserver.WithIfNotExists())
	if !errors.Is(err, fileserver.ErrPermission) {
		t.Fatalf("Upload error = %v, want ErrPermission", err)
	}
	if r.reads != 0 {
		t.Fatalf("Upload read the input %d time(s) before rejecting the option", r.reads)
	}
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
