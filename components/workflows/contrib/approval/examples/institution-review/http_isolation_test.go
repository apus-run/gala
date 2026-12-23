package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apus-run/gala/components/workflows/contrib/approval"
	"github.com/apus-run/gala/pkg/jwtx"
)

func TestT09HTTPRevokesSessionAndLinkAfterRejoin(t *testing.T) {
	h := setupHTTPIsolation(t)
	f, ctx := h.isolationFixture, t.Context()
	other := approval.Actor{TenantID: "C", MemberRef: "C-audit-1", UserID: auditor.UserID}
	check(t, f.app.joinMembership(ctx, owner, other))
	old := f.openTask(auditor, "before-departure", "v1")
	otherTask := f.openTask(other, "other-tenant", "v1")

	oldCookie := h.login(auditor.TenantID)
	h.assertSession(oldCookie, auditor)
	oldLink := h.issueLink(old.ID, oldCookie)
	h.assertDownload(oldLink, oldCookie, "ledger V1")
	h.request(http.MethodGet, oldLink, nil, nil, http.StatusUnauthorized)
	otherCookie := h.login(other.TenantID)
	otherLink := h.issueLink(otherTask.ID, otherCookie)
	h.assertDownload(otherLink, otherCookie, "redacted contract V1")
	h.request(http.MethodGet, oldLink, nil, otherCookie, http.StatusNotFound)

	check(t, f.app.leaveMembership(ctx, owner, auditor))
	h.request(http.MethodGet, "/session", nil, oldCookie, http.StatusUnauthorized)
	h.request(http.MethodGet, oldLink, nil, oldCookie, http.StatusUnauthorized)
	h.request(http.MethodPost, "/session", h.credentials(auditor.TenantID, h.password), nil, http.StatusUnauthorized)

	rejoined := auditor
	rejoined.MemberRef = "B-audit-2"
	check(t, f.app.joinMembership(ctx, owner, rejoined))
	f.assertStaleRows(old)
	current := f.openTask(rejoined, "after-rejoin", "v1")
	freshCookie := h.login(rejoined.TenantID)
	h.assertSession(freshCookie, rejoined)
	h.request(http.MethodGet, "/session", nil, oldCookie, http.StatusUnauthorized)
	h.request(http.MethodGet, oldLink, nil, oldCookie, http.StatusUnauthorized)
	h.request(http.MethodGet, oldLink, nil, freshCookie, http.StatusNotFound)
	h.request(http.MethodPost, "/tasks/"+old.ID+"/material-link", nil, freshCookie, http.StatusNotFound)
	freshLink := h.issueLink(current.ID, freshCookie)
	h.request(http.MethodGet, freshLink, nil, oldCookie, http.StatusUnauthorized)
	h.assertDownload(freshLink, freshCookie, "ledger V1")

	// Sending the old Cookie explicitly proves logout revokes it server-side.
	h.request(http.MethodPost, "/logout", nil, freshCookie, http.StatusNoContent)
	h.request(http.MethodGet, "/session", nil, freshCookie, http.StatusUnauthorized)
	h.request(http.MethodGet, freshLink, nil, freshCookie, http.StatusUnauthorized)
	h.assertDownload(otherLink, otherCookie, "redacted contract V1")
	check(t, f.app.revoke(ctx, owner, otherTask.ID))
	h.assertSession(otherCookie, other)
	h.request(http.MethodGet, otherLink, nil, otherCookie, http.StatusNotFound)
}

func TestT09HTTPRevokesSessionAndLinkAfterMaterialReplacement(t *testing.T) {
	h := setupHTTPIsolation(t)
	f := h.isolationFixture
	old := f.openTask(auditor, "old-material", "v1")
	h.request(http.MethodPost, "/session", h.credentials(auditor.TenantID, "wrong-password"), nil, http.StatusUnauthorized)
	oldCookie := h.login(auditor.TenantID)
	h.assertSession(oldCookie, auditor)
	oldLink := h.issueLink(old.ID, oldCookie)
	h.assertDownload(oldLink, oldCookie, "ledger V1")

	f.replaceMaterial("v2")
	f.assertStaleRows(old)
	h.request(http.MethodGet, "/session", nil, oldCookie, http.StatusUnauthorized)
	h.request(http.MethodGet, oldLink, nil, oldCookie, http.StatusUnauthorized)
	h.request(http.MethodPost, "/tasks/"+old.ID+"/material-link", nil, oldCookie, http.StatusUnauthorized)

	current := f.openTask(auditor, "current-material", "v2")
	freshCookie := h.login(auditor.TenantID)
	h.assertSession(freshCookie, auditor)
	h.request(http.MethodGet, oldLink, nil, freshCookie, http.StatusNotFound)
	h.request(http.MethodPost, "/tasks/"+old.ID+"/material-link", nil, freshCookie, http.StatusNotFound)
	freshLink := h.issueLink(current.ID, freshCookie)
	h.request(http.MethodGet, freshLink, nil, oldCookie, http.StatusUnauthorized)
	h.assertDownload(freshLink, freshCookie, "ledger V2")
}

type httpIsolationFixture struct {
	isolationFixture
	server   *httptest.Server
	password string
}

func setupHTTPIsolation(t *testing.T) httpIsolationFixture {
	t.Helper()
	f := setupIsolation(t)
	dir := t.TempDir()
	for name, contents := range map[string]string{
		"ledger/v1": "ledger V1", "ledger/v2": "ledger V2", "redacted-contract/v1": "redacted contract V1",
	} {
		path := filepath.Join(dir, name)
		check(t, os.MkdirAll(filepath.Dir(path), 0o700))
		check(t, os.WriteFile(path, []byte(contents), 0o600))
	}
	const password = "reviewer-test-password"
	hash, err := jwtx.Encrypt(password)
	check(t, err)
	handler, err := newReviewHTTP(t.Context(), f.app, os.DirFS(dir), map[string]string{auditor.UserID: hash})
	check(t, err)
	server := httptest.NewTLSServer(handler)
	server.Client().CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	t.Cleanup(server.Close)
	return httpIsolationFixture{isolationFixture: f, server: server, password: password}
}

func (h httpIsolationFixture) credentials(tenant, password string) map[string]string {
	return map[string]string{"tenant": tenant, "user": auditor.UserID, "password": password}
}

func (h httpIsolationFixture) login(tenant string) *http.Cookie {
	h.t.Helper()
	header, _ := h.request(http.MethodPost, "/session", h.credentials(tenant, h.password), nil, http.StatusNoContent)
	for _, cookie := range (&http.Response{Header: header}).Cookies() {
		if cookie.Name == reviewSessionCookie && cookie.Value != "" && cookie.Path == "/" &&
			cookie.HttpOnly && cookie.Secure && cookie.SameSite == http.SameSiteStrictMode {
			return cookie
		}
	}
	h.t.Fatal("login did not return a protected session cookie")
	return nil
}

func (h httpIsolationFixture) assertSession(cookie *http.Cookie, want approval.Actor) {
	h.t.Helper()
	_, body := h.request(http.MethodGet, "/session", nil, cookie, http.StatusOK)
	var got approval.Actor
	check(h.t, json.Unmarshal(body, &got))
	if got != want {
		h.t.Fatalf("session actor = %+v, want %+v", got, want)
	}
}

func (h httpIsolationFixture) issueLink(taskID string, cookie *http.Cookie) string {
	h.t.Helper()
	_, body := h.request(http.MethodPost, "/tasks/"+taskID+"/material-link", nil, cookie, http.StatusCreated)
	var link struct{ URL string }
	check(h.t, json.Unmarshal(body, &link))
	if !strings.HasPrefix(link.URL, "/materials/") {
		h.t.Fatalf("unexpected download link %q", link.URL)
	}
	return link.URL
}

func (h httpIsolationFixture) assertDownload(link string, cookie *http.Cookie, want string) {
	h.t.Helper()
	headers, body := h.request(http.MethodGet, link, nil, cookie, http.StatusOK)
	if string(body) != want || headers.Get("Content-Disposition") != "attachment" {
		h.t.Fatalf("download response = %q, disposition %q", body, headers.Get("Content-Disposition"))
	}
}

func (h httpIsolationFixture) request(method, path string, input any, cookie *http.Cookie, status int) (http.Header, []byte) {
	h.t.Helper()
	var payload []byte
	if input != nil {
		var err error
		payload, err = json.Marshal(input)
		check(h.t, err)
	}
	req, err := http.NewRequestWithContext(h.t.Context(), method, h.server.URL+path, bytes.NewReader(payload))
	check(h.t, err)
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	res, err := h.server.Client().Do(req)
	check(h.t, err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	check(h.t, err)
	if res.StatusCode != status || res.Header.Get("Cache-Control") != "private, no-store" {
		h.t.Fatalf("%s %s = %d %q, cache %q, want %d and no-store",
			method, path, res.StatusCode, body, res.Header.Get("Cache-Control"), status)
	}
	if status >= 400 && (strings.Contains(string(body), "ledger V") || strings.Contains(string(body), "redacted contract")) {
		h.t.Fatalf("denied response included material bytes: %q", body)
	}
	return res.Header, body
}
