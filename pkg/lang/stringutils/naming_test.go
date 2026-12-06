package stringutils_test

import (
	"fmt"
	"testing"

	"github.com/apus-run/gala/pkg/lang/stringutils"
)

func TestNaming(t *testing.T) {
	for _, tc := range []struct {
		input, snake, kebab, camel, headline, slug string
	}{
		{"HTTPServerID", "http_server_id", "http-server-id", "httpServerId", "Http Server Id", "httpserverid"},
		{"UserID", "user_id", "user-id", "userId", "User Id", "userid"},
		{" API__response / time! ", "api_response_time", "api-response-time", "apiResponseTime", "Api Response Time", "api-response-time"},
		{"ÉcoleHTTP2Serveur", "école_http2_serveur", "école-http2-serveur", "écoleHttp2Serveur", "École Http2 Serveur", "écolehttp2serveur"},
		{"Café：部署 2026", "café_部署_2026", "café-部署-2026", "café部署2026", "Café 部署 2026", "café-部署-2026"},
		{"123", "123", "123", "123", "123", "123"},
		{" ___🙂! ", "", "", "", "", ""},
		{"", "", "", "", "", ""},
	} {
		t.Run(tc.input, func(t *testing.T) {
			for _, op := range []struct {
				name string
				fn   func(string) string
				want string
			}{
				{"Snake", stringutils.Snake, tc.snake},
				{"Kebab", stringutils.Kebab, tc.kebab},
				{"Camel", stringutils.Camel, tc.camel},
				{"Headline", stringutils.Headline, tc.headline},
				{"Slug", stringutils.Slug, tc.slug},
			} {
				if got := op.fn(tc.input); got != op.want {
					t.Errorf("%s(%q) = %q, want %q", op.name, tc.input, got, op.want)
				}
			}
		})
	}
}

func Example() {
	fmt.Println(stringutils.Snake("HTTPServerID"))
	fmt.Println(stringutils.Kebab("HTTPServerID"))
	fmt.Println(stringutils.Camel("user_id"))
	fmt.Println(stringutils.Headline("emailNotificationSent"))
	fmt.Println(stringutils.Slug("Café 与 Go！"))
	// Output:
	// http_server_id
	// http-server-id
	// userId
	// Email Notification Sent
	// café-与-go
}
