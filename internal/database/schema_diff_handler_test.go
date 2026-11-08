package database

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSchemaDiffPostCannotCreateM1Draft(t *testing.T) {
	h, _, _ := testHandlers(t)
	req := httptest.NewRequest(http.MethodPost, "http://example.com/databases/1/schemas/diff", nil)
	req.Header.Set("X-Test-User", "editor")
	w := httptest.NewRecorder()
	h.routes().ServeHTTP(w, req)
	if w.Code != 404 {
		t.Fatalf("legacy schema diff POST status=%d, want 404", w.Code)
	}
}
