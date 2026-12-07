package claimcheck

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"
)

func TestCodecFramesAndLimits(t *testing.T) {
	codec := New(nil, WithCompressThreshold(64))
	raw := map[string]string{"$gala_cc": "1", "blob": "business-key"}
	payload, err := codec.Marshal(t.Context(), raw)
	check(t, err)
	var decoded map[string]string
	check(t, codec.Unmarshal(t.Context(), payload, &decoded))
	if payload[0] != rawPayload || !maps.Equal(raw, decoded) {
		t.Fatalf("business JSON round trip = %v", decoded)
	}
	source := strings.Repeat("compressed", 1000)
	wrapped, err := codec.Marshal(t.Context(), source)
	check(t, err)
	var restored string
	check(t, codec.Unmarshal(t.Context(), wrapped, &restored))
	if wrapped[0] != wrappedPayload || restored != source {
		t.Fatal("compressed payload round trip failed")
	}
	limited := New(nil, WithMaxDecompressedBytes(64))
	if err := limited.Unmarshal(t.Context(), wrapped, &restored); !errors.Is(err, ErrDecompressedTooLarge) {
		t.Fatalf("decompression safety limit error = %v", err)
	}
}

func TestCodecOffloadChecksum(t *testing.T) {
	blobs := make(blobMap)
	codec := New(nil, WithBlobStore(blobs), WithOffloadThreshold(1), WithCompressor(nil))
	first, err := codec.Marshal(t.Context(), "one durable payload")
	check(t, err)
	second, err := codec.Marshal(t.Context(), "one durable payload")
	check(t, err)
	var restored string
	check(t, codec.Unmarshal(t.Context(), first, &restored))
	if restored != "one durable payload" || len(blobs) != 1 || !bytes.Equal(first, second) {
		t.Fatalf("content-addressed round trip = %q, stored blobs = %d", restored, len(blobs))
	}
	for key := range blobs {
		blobs[key] = []byte("corruption")
	}
	if err := codec.Unmarshal(t.Context(), first, &restored); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("tampered blob error = %v", err)
	}
}

func TestCodecPropagatesContextToBlobIO(t *testing.T) {
	type marker struct{}
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), marker{}, "caller"))
	defer cancel()
	blobs := blockingBlob{entered: make(chan context.Context, 1)}
	codec := New(nil, WithBlobStore(blobs), WithOffloadThreshold(1))
	errs := make(chan error, 1)
	go func() {
		_, err := codec.Marshal(ctx, "data")
		errs <- err
	}()
	select {
	case actual := <-blobs.entered:
		if actual.Value(marker{}) != "caller" {
			t.Fatal("blob I/O lost the calling context")
		}
	case <-time.After(time.Second):
		t.Fatal("did not enter blob I/O")
	}
	cancel()
	select {
	case err := <-errs:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("blob I/O is cancelled: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("blob I/O outlived cancellation")
	}
}

func TestCodecBlobKeyAndDelete(t *testing.T) {
	blobs := make(blobMap)
	codec := New(nil, WithBlobStore(blobs), WithOffloadThreshold(1), WithCompressor(nil))
	encoded, err := codec.Marshal(t.Context(), "offloaded")
	check(t, err)
	key, ok := codec.BlobKey(encoded)
	if !ok || key == "" {
		t.Fatalf("BlobKey = (%q, %v), want non-empty key", key, ok)
	}
	if _, ok := codec.BlobKey([]byte{rawPayload, '"', 'x', '"'}); ok {
		t.Fatal("raw payload unexpectedly reported a blob key")
	}
	check(t, codec.DeleteBlob(t.Context(), key))
	if _, exists := blobs[key]; exists {
		t.Fatalf("blob %q was not deleted", key)
	}
}

type blobMap map[string][]byte

func (b blobMap) Put(_ context.Context, key string, data []byte) error {
	b[key] = bytes.Clone(data)
	return nil
}
func (b blobMap) Get(_ context.Context, key string) ([]byte, error) { return bytes.Clone(b[key]), nil }
func (b blobMap) Delete(_ context.Context, key string) error {
	delete(b, key)
	return nil
}

type blockingBlob struct {
	entered chan context.Context
}

func (b blockingBlob) Put(ctx context.Context, _ string, _ []byte) error {
	b.entered <- ctx
	<-ctx.Done()
	return ctx.Err()
}
func (blockingBlob) Get(context.Context, string) ([]byte, error) {
	return nil, errors.New("unexpected blob read")
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
