package fileserver_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/apus-run/gala/components/fileserver"
	"github.com/apus-run/gala/components/fileserver/fileservertest"
)

func TestReadAllWithLimit(t *testing.T) {
	readErr := errors.New("read failed")
	closeErr := errors.New("close failed")
	for _, tc := range []struct {
		name     string
		reader   io.Reader
		limit    int64
		closeErr error
		want     string
		wantErr  error
	}{
		{name: "exactly at limit", reader: strings.NewReader("abcd"), limit: 4, want: "abcd"},
		{
			name: "one byte over", limit: 4, wantErr: fileserver.ErrTooLarge,
			// Reading beyond the fifth byte would reach the injected error.
			reader: io.MultiReader(strings.NewReader("abcde"), iotest.ErrReader(readErr)),
		},
		{
			name: "read error at limit", limit: 4, closeErr: closeErr, wantErr: readErr,
			reader: io.MultiReader(strings.NewReader("abcd"), iotest.ErrReader(readErr)),
		},
		{name: "close error", reader: strings.NewReader("ab"), limit: 4, closeErr: closeErr, wantErr: closeErr},
		{name: "empty at zero limit", reader: strings.NewReader(""), limit: 0},
		{name: "one byte at zero limit", reader: strings.NewReader("a"), limit: 0, wantErr: fileserver.ErrTooLarge},
		{name: "largest limit", reader: strings.NewReader("abcd"), limit: math.MaxInt64, want: "abcd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &countedReadCloser{Reader: tc.reader, closeErr: tc.closeErr}
			data, err := fileserver.ReadAllWithLimit(t.Context(), readBodyStore{body: body}, "docs/report", tc.limit)
			if body.closeCalls != 1 {
				t.Errorf("Close called %d times, want 1", body.closeCalls)
			}
			if tc.wantErr == nil {
				if err != nil || string(data) != tc.want {
					t.Errorf("got %q, %v, want %q, nil", data, err, tc.want)
				}
				return
			}
			if data != nil || !errors.Is(err, tc.wantErr) {
				t.Errorf("got %#v, %v, want nil, %v", data, err, tc.wantErr)
			}
			if tc.wantErr == readErr && err != readErr {
				t.Errorf("got %v, want the original read error", err)
			}
		})
	}
}

func TestReadJSON(t *testing.T) {
	type BackupEntry struct {
		Key  string `json:"key"`
		Size int64  `json:"size"`
	}
	const manifest = `[{"key":"backup.bin","size":4096}]`
	const limit = int64(len(manifest))
	read := func(t *testing.T, data string, maxBytes int64) ([]BackupEntry, error) {
		t.Helper()
		const key = "backups/manifest.json"
		store := fileservertest.NewMemStore()
		if err := store.Upload(t.Context(), key, strings.NewReader(data)); err != nil {
			t.Fatal(err)
		}
		return fileserver.ReadJSON[[]BackupEntry](t.Context(), store, key, maxBytes)
	}

	t.Run("exactly at limit", func(t *testing.T) {
		got, err := read(t, manifest, limit)
		want := []BackupEntry{{Key: "backup.bin", Size: 4096}}
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("ReadJSON = (%v, %v), want (%v, nil)", got, err, want)
		}
	})

	t.Run("one byte over", func(t *testing.T) {
		got, err := read(t, manifest+"\n", limit)
		if got != nil || !errors.Is(err, fileserver.ErrTooLarge) {
			t.Fatalf("ReadJSON = (%#v, %v), want (nil, ErrTooLarge)", got, err)
		}
	})

	t.Run("type error after key", func(t *testing.T) {
		const bad = `[{"key":"backup.bin","size":"large"}]`
		var partial []BackupEntry
		nativeErr := json.Unmarshal([]byte(bad), &partial)
		if !slices.Equal(partial, []BackupEntry{{Key: "backup.bin"}}) {
			t.Fatalf("direct Unmarshal filled %+v, want only the key", partial)
		}
		if typeErr, ok := nativeErr.(*json.SemanticError); !ok || typeErr.JSONPointer != "/0/size" {
			t.Fatalf("direct Unmarshal error = %v, want a type error at /0/size", nativeErr)
		}
		got, err := read(t, bad, int64(len(bad)))
		if got != nil || !reflect.DeepEqual(err, nativeErr) {
			t.Fatalf("ReadJSON = (%#v, %T %v), want (nil, %T %v)", got, err, err, nativeErr, nativeErr)
		}
	})
}

type readBodyStore struct {
	fileserver.Storage
	body io.ReadCloser
}

func (s readBodyStore) Read(context.Context, string, ...fileserver.ReadOpt) (io.ReadCloser, error) {
	return s.body, nil
}

type countedReadCloser struct {
	io.Reader
	closeCalls int
	closeErr   error
}

func (r *countedReadCloser) Close() error {
	r.closeCalls++
	return r.closeErr
}
