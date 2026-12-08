package session_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/apus-run/gala/components/authn"
	"github.com/apus-run/gala/components/authn/store/memory"
	"github.com/apus-run/gala/components/ginx/examples/cookie"
	"github.com/apus-run/gala/components/ginx/examples/session"
	"github.com/apus-run/gala/components/token"
	"github.com/stretchr/testify/require"
)

func TestCredentialDelivery(t *testing.T) {
	const secret = "example-secret-for-testing-32-bytes"
	sessionRouter, err := session.New(session.Config{Store: memory.NewStore(), Secret: secret, Secure: true})
	require.NoError(t, err)
	for _, tc := range []struct {
		name       string
		router     http.Handler
		hasRefresh bool
	}{
		{"session", sessionRouter, true},
		{"cookie", cookie.New(secret, true), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			post := func(path, bearer string, cookies []*http.Cookie, csrf bool) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"username":"alice","password":"secret"}`))
				req.Header.Set("Content-Type", "application/json")
				if bearer != "" {
					req.Header.Set("Authorization", "Bearer "+bearer)
				}
				for _, c := range cookies {
					req.AddCookie(c)
					if csrf && c.Name == token.XSRFCookieName {
						req.Header.Set(token.XSRFHeaderKey, c.Value)
					}
				}
				w := httptest.NewRecorder()
				tc.router.ServeHTTP(w, req)
				return w
			}
			checkBrowser := func(w *httptest.ResponseRecorder) []*http.Cookie {
				t.Helper()
				require.Equal(t, http.StatusOK, w.Code)
				cookies := w.Result().Cookies()
				count := 0
				for _, c := range cookies {
					if c.Name == token.XSRFCookieName {
						continue
					}
					require.True(t, c.HttpOnly)
					require.True(t, c.Secure)
					require.NotEmpty(t, c.Value)
					require.NotContains(t, w.Body.String(), c.Value)
					count++
				}
				if tc.hasRefresh {
					require.Equal(t, 2, count)
				} else {
					require.Equal(t, 1, count)
				}
				return cookies
			}
			browser := checkBrowser(post("/login", "", nil, false))
			api := post("/api/login", "", nil, false)
			require.Equal(t, http.StatusOK, api.Code)
			require.Empty(t, api.Result().Cookies())
			var login struct{ Data authn.TokenPair }
			require.NoError(t, json.Unmarshal(api.Body.Bytes(), &login))
			require.NotEmpty(t, login.Data.AccessToken)
			if tc.hasRefresh {
				require.Equal(t, http.StatusUnauthorized, post("/api/refresh", "", browser, true).Code)
				require.Equal(t, http.StatusForbidden, post("/refresh", "", browser, false).Code)
				checkBrowser(post("/refresh", "", browser, true))
				require.NotEmpty(t, login.Data.RefreshToken)
				apiRefresh := post("/api/refresh", login.Data.RefreshToken, nil, false)
				require.Equal(t, http.StatusOK, apiRefresh.Code)
				require.Empty(t, apiRefresh.Result().Cookies())
				var rotated struct{ Data authn.TokenPair }
				require.NoError(t, json.Unmarshal(apiRefresh.Body.Bytes(), &rotated))
				require.NotEmpty(t, rotated.Data.RefreshToken)
				require.NotEqual(t, login.Data.RefreshToken, rotated.Data.RefreshToken)
			}
		})
	}
}
