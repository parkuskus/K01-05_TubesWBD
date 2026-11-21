package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"if3110.local/db-platform/internal/auth"
)

func TestAPIProxyCSRFRequiresExactFrontendOrigin(t *testing.T) {
	for _, origin := range []string{"https://workspace.example", "http://workspace.example", "https://attacker.example"} {
		t.Run(origin, func(t *testing.T) {
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					_, _ = w.Write([]byte(auth.CSRFToken(r)))
					return
				}
				w.WriteHeader(http.StatusNoContent)
			})
			handler, err := protectRoutes(Config{
				API:             next,
				CSRFKey:         []byte("01234567890123456789012345678901"),
				FrontendOrigins: []string{"https://workspace.example"},
			}, next)
			if err != nil {
				t.Fatal(err)
			}
			bootstrap := httptest.NewRecorder()
			handler.ServeHTTP(bootstrap, httptest.NewRequest("GET", "http://backend.internal/api/v1/csrf", nil))
			request := httptest.NewRequest("POST", "http://backend.internal/api/v1/auth/login", strings.NewReader(`{}`))
			request.Header.Set("Origin", origin)
			request.Header.Set("X-CSRF-Token", bootstrap.Body.String())
			for _, cookie := range bootstrap.Result().Cookies() {
				request.AddCookie(cookie)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if origin == "https://workspace.example" {
				if response.Code != 204 {
					t.Fatalf("trusted proxy origin rejected: %d", response.Code)
				}
			} else {
				if response.Code != 403 {
					t.Fatalf("untrusted origin accepted: %d", response.Code)
				}
				var body struct {
					Error struct {
						Code string `json:"code"`
					} `json:"error"`
				}
				if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || body.Error.Code != "CSRF_INVALID" {
					t.Fatal("CSRF response was not JSON")
				}
			}
		})
	}
}

// GO-2025-3884 / CVE-2025-47909: trusting a host in gorilla/csrf must
// not also trust its plaintext origin. Exercise the complete outer wrapper
// with a valid signed cookie/token, so token rejection cannot hide a bypass.
func TestTrustedFrontendCSRFDowngradeCannotReachMutation(t *testing.T) {
	for _, test := range []struct {
		name, origin, referer, fetchSite string
		want                             int
	}{
		{"trusted HTTPS", "https://workspace.example:8443", "", "same-site", 204},
		{"HTTP downgrade", "http://workspace.example:8443", "", "same-site", 403},
		{"HTTP downgrade spoofed metadata", "http://workspace.example:8443", "", "same-origin", 403},
		{"wrong port", "https://workspace.example:8444", "", "same-site", 403},
		{"plaintext referer without origin", "", "http://workspace.example:8443/form", "", 403},
	} {
		t.Run(test.name, func(t *testing.T) {
			mutated := false
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					_, _ = w.Write([]byte(auth.CSRFToken(r)))
					return
				}
				mutated = true
				w.WriteHeader(http.StatusNoContent)
			})
			handler, err := protectRoutes(Config{API: next,
				CSRFKey: []byte("01234567890123456789012345678901"), SecureCookies: true,
				FrontendOrigins: []string{"https://workspace.example:8443"}}, next)
			if err != nil {
				t.Fatal(err)
			}
			bootstrap := httptest.NewRecorder()
			handler.ServeHTTP(bootstrap, httptest.NewRequest(http.MethodGet, "http://backend.internal/api/v1/csrf", nil))
			if bootstrap.Body.Len() == 0 {
				t.Fatal("missing signed CSRF bootstrap")
			}
			request := httptest.NewRequest(http.MethodPost, "http://backend.internal/api/v1/mutation", strings.NewReader(`{}`))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("X-CSRF-Token", bootstrap.Body.String())
			request.Header.Set("Origin", test.origin)
			request.Header.Set("Referer", test.referer)
			request.Header.Set("Sec-Fetch-Site", test.fetchSite)
			for _, cookie := range bootstrap.Result().Cookies() {
				request.AddCookie(cookie)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.want || mutated != (test.want == http.StatusNoContent) {
				t.Fatalf("status/mutated = %d/%t, want %d/%t", response.Code, mutated, test.want, test.want == http.StatusNoContent)
			}
		})
	}
}
