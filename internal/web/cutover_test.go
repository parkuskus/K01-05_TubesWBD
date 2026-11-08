package web

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"if3110.local/db-platform/internal/api"
	"if3110.local/db-platform/internal/auth"
)

func TestAPIOnlyDisablesLegacyPagesAndExecutions(t *testing.T) {
	sessions := &fakeSessions{authenticated: true, createdFor: "1"}
	apiHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			_, _ = w.Write([]byte(auth.CSRFToken(r)))
			return
		}
		w.WriteHeader(204)
	})
	h, err := New(Config{Authenticator: &fakeAuthenticator{}, Sessions: sessions, API: apiHandler, APIOnly: true, CSRFKey: []byte("01234567890123456789012345678901")})
	if err != nil {
		t.Fatal(err)
	}
	bootstrap := httptest.NewRecorder()
	h.ServeHTTP(bootstrap, httptest.NewRequest("GET", "/api/v1/csrf", nil))
	if bootstrap.Code != 200 {
		t.Fatal(bootstrap.Code)
	}
	for _, method := range []string{"GET", "POST"} {
		for _, path := range []string{"/", "/login", "/logout", "/platform/users", "/databases/1/migrations", "/databases/1/migrations/1/execute", "/static/styles.css"} {
			r := httptest.NewRequest(method, "http://example.com"+path, nil)
			r.Header.Set("X-CSRF-Token", bootstrap.Body.String())
			for _, cookie := range bootstrap.Result().Cookies() {
				r.AddCookie(cookie)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != 404 {
				t.Fatalf("%s %s: %d", method, path, w.Code)
			}
		}
	}
	fallback := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		api.WriteError(w, 404, "NOT_FOUND", "Endpoint tidak ditemukan.")
	})
	h, err = New(Config{Authenticator: &fakeAuthenticator{}, Sessions: sessions, API: fallback, APIOnly: true, CSRFKey: []byte("01234567890123456789012345678901")})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/missing", nil))
	if w.Code != 404 || w.Header().Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("unknown API: %d %s", w.Code, w.Body.String())
	}
}
