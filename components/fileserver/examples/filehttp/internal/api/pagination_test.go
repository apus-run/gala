package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/fileserver/examples/filehttp/internal/model"
	"github.com/apus-run/gala/components/fileserver/examples/filehttp/internal/repo"
	"github.com/apus-run/gala/components/fileserver/examples/filehttp/internal/service"
)

func TestFileListPagination(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, path := range []string{"/api/files", "/api/files/public"} {
		t.Run(path, func(t *testing.T) {
			provider, err := db.NewDB(sqlite.Open(t.TempDir()+"/page.db"), &gorm.Config{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = provider.Close() })
			g := provider.DB(t.Context())
			if err := g.AutoMigrate(&model.FileMeta{}, &model.UserFile{}); err != nil {
				t.Fatal(err)
			}
			r := gin.New()
			NewFileHandler(service.NewFileService(repo.New(provider), nil, 1<<20), nil, 1<<20).Register(r)
			request := func(query string, status int) []byte {
				t.Helper()
				req := httptest.NewRequest(http.MethodGet, path+"?folder=inbox&"+query, nil)
				if path == "/api/files" {
					req.Header.Set("X-User-ID", "1")
				}
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				if w.Code != status {
					t.Fatalf("%s: HTTP %d: %s", query, w.Code, w.Body.String())
				}
				return w.Body.Bytes()
			}
			page := func(query string, want []int, total int) string {
				t.Helper()
				var result struct {
					Data struct {
						Rows  []map[string]json.RawMessage `json:"data"`
						Next  *string                      `json:"next_cursor"`
						Total *int                         `json:"total"`
					}
				}
				if err := json.Unmarshal(request(query, 200), &result); err != nil {
					t.Fatal(err)
				}
				var ids []int
				for _, row := range result.Data.Rows {
					var name string
					if err := json.Unmarshal(row["file_name"], &name); err != nil {
						t.Fatal(err)
					}
					var id int
					if _, err := fmt.Sscanf(name, "file-%d", &id); err != nil {
						t.Fatal(err)
					}
					if len(row["i"])+len(row["t"])+len(row["sort_id"]) > 0 {
						t.Fatalf("internal position in row %s", row)
					}
					ids = append(ids, id)
				}
				if !slices.Equal(ids, want) {
					t.Fatalf("%s: rows %v want %v", query, ids, want)
				}
				if total >= 0 {
					if result.Data.Total == nil || *result.Data.Total != total || result.Data.Next != nil {
						t.Fatalf("numbered response %+v", result.Data)
					}
					return ""
				}
				if result.Data.Next == nil || result.Data.Total != nil {
					t.Fatalf("cursor response %+v", result.Data)
				}
				return *result.Data.Next
			}
			tied := time.Date(2026, 1, 1, 12, 30, 0, 123456789, time.FixedZone("TEST", 3600))
			add := func(id int, at time.Time) {
				t.Helper()
				name := fmt.Sprintf("file-%d", id)
				meta := model.FileMeta{ID: uint64(id), FileHash: name, FileName: name, StorageKey: name, CreatedAt: at}
				link := model.UserFile{ID: uint64(200 - id), UserID: 1, Folder: "inbox", FileHash: name, FileName: name, CreatedAt: at}
				if err := g.Create(&meta).Error; err != nil {
					t.Fatal(err)
				}
				if err := g.Create(&link).Error; err != nil {
					t.Fatal(err)
				}
			}
			for id := 1; id <= 4; id++ {
				add(id, tied)
			}
			// The extra links must neither leak into the private page nor duplicate a public file.
			for _, other := range []model.UserFile{
				{ID: 201, UserID: 2, Folder: "inbox", FileHash: "file-1", FileName: "foreign", CreatedAt: tied},
				{ID: 202, UserID: 1, Folder: "elsewhere", FileHash: "other", FileName: "outside", CreatedAt: tied},
			} {
				if err := g.Create(&other).Error; err != nil {
					t.Fatal(err)
				}
			}
			if path == "/api/files" {
				other := model.FileMeta{FileHash: "other", FileName: "outside", StorageKey: "other", ID: 200, CreatedAt: tied}
				if err := g.Create(&other).Error; err != nil {
					t.Fatal(err)
				}
			}
			first, last := []int{4, 3}, []int{2, 1}
			if path == "/api/files" {
				first, last = []int{1, 2}, []int{3, 4}
			}
			page("page=1&page_size=2", first, 4)
			page("page=2&page_size=2", last, 4)
			cursor := page("cursor=&page_size=2", first, -1)
			if cursor == "" {
				t.Fatal("missing continuation")
			}
			add(5, tied.Add(time.Second))
			if next := page("cursor="+url.QueryEscape(cursor)+"&page_size=2", last, -1); next != "" {
				t.Fatal("extra page on exact boundary")
			}
			request("cursor=%25", 400)
			request("page=2&cursor=", 400)
			request("cursor=&cursor=", 400)
		})
	}
}
