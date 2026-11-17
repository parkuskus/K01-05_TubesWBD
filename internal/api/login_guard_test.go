package api

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"if3110.local/db-platform/internal/telemetry"
)

func TestLoginBudgetExpiresAndSuccessResetsAccount(t *testing.T) {
	g := newLoginGuard()
	now := time.Unix(1000, 0)
	g.now = func() time.Time { return now }
	for i := 0; i < loginAccountLimit; i++ {
		finish, wait := g.begin([]string{" Emilio ", "EMILIO", "emilio"}[i%3])
		if finish == nil || wait != 0 {
			t.Fatal("budget exhausted too early")
		}
		finish(false)
	}
	if finish, wait := g.begin("Emilio"); finish != nil || wait != loginWindow {
		t.Fatal("account budget bypassed")
	}
	finish, _ := g.begin("another-account")
	if finish == nil {
		t.Fatal("one account blocked unrelated accounts")
	}
	finish(false)
	now = now.Add(loginWindow)
	finish, _ = g.begin("Emilio")
	if finish == nil {
		t.Fatal("expired budget did not recover")
	}
	finish(true)
	for i := 0; i < loginAccountLimit; i++ {
		finish, _ = g.begin("Emilio")
		if finish == nil {
			t.Fatal("successful login did not reset account budget")
		}
		finish(false)
	}
}

func TestLoginGlobalBudgetBoundsSprayedUsernamesAndState(t *testing.T) {
	g := newLoginGuard()
	now := time.Unix(1000, 0)
	g.now = func() time.Time { return now }
	for i := 0; i < loginGlobalLimit; i++ {
		finish, _ := g.begin(fmt.Sprintf("synthetic-%d", i))
		if finish == nil {
			t.Fatal("global budget exhausted too early")
		}
		finish(false)
	}
	for i := 0; i < 1000; i++ {
		if finish, wait := g.begin(fmt.Sprintf("spray-%d", i)); finish != nil || wait <= 0 {
			t.Fatal("spray bypassed global budget")
		}
	}
	if len(g.accounts) != loginGlobalLimit {
		t.Fatal("blocked attempts grew account state")
	}
	now = now.Add(loginWindow)
	finish, _ := g.begin("recovered")
	if finish == nil || len(g.accounts) != 1 {
		t.Fatal("expired state was not reclaimed")
	}
	finish(false)
}

func TestLoginConcurrencyRejectsWithoutWaiting(t *testing.T) {
	g := newLoginGuard()
	var admitted atomic.Int32
	var start sync.WaitGroup
	var done sync.WaitGroup
	release := make(chan struct{})
	start.Add(20)
	done.Add(20)
	for i := 0; i < 20; i++ {
		go func(i int) {
			defer done.Done()
			finish, _ := g.begin(fmt.Sprintf("concurrent-%d", i))
			if finish != nil {
				admitted.Add(1)
			}
			start.Done()
			<-release
			if finish != nil {
				finish(false)
				finish(false)
			}
		}(i)
	}
	start.Wait()
	if admitted.Load() != loginConcurrency {
		t.Errorf("admitted %d, want %d", admitted.Load(), loginConcurrency)
	}
	close(release)
	done.Wait()
	finish, _ := g.begin("after-release")
	if finish == nil {
		t.Fatal("capacity not released")
	}
	finish(false)
}

func TestLoginAPIThrottlesBeforeAuthenticatorAndDoesNotLeakCredentials(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(telemetry.NewLogger(&logs))
	t.Cleanup(func() { slog.SetDefault(previous) })
	client, authenticator, _ := newAuthTestClient(t)
	for i := 0; i < loginAccountLimit; i++ {
		assertAPIStatus(t, client.request("POST", "/api/v1/auth/login", `{"username":"private-account","password":"private-password"}`, "http://example.com", true), 401, "INVALID_CREDENTIALS")
	}
	response := client.request("POST", "/api/v1/auth/login", `{"username":" PRIVATE-ACCOUNT ","password":"private-password"}`, "http://example.com", true)
	assertAPIStatus(t, response, 429, "LOGIN_RATE_LIMITED")
	assertAPIStatus(t, client.request("POST", "/api/v1/auth/login", `{"username":"private-account","password":"private-password"}`, "http://example.com", false), 403, "CSRF_INVALID")
	if response.Header().Get("Retry-After") != "60" || authenticator.calls != loginAccountLimit {
		t.Fatal("throttled login reached authenticator or lacks Retry-After")
	}
	if strings.Contains(logs.String()+response.Body.String(), "private-") {
		t.Fatal("login telemetry leaked credentials")
	}
	if !strings.Contains(logs.String(), "LOGIN_RATE_LIMITED") || !strings.Contains(logs.String(), "INVALID_CREDENTIALS") {
		t.Fatal("missing failure/throttling activity")
	}
	// Authenticated reads/CSRF and another account do not consume this account's budget.
	if got := client.request("GET", "/api/v1/csrf", "", "", false); got.Code != 200 {
		t.Fatal("CSRF blocked by login budget")
	}
	if got := client.request("POST", "/api/v1/auth/login", `{"username":"Emilio","password":"correct-password"}`, "http://example.com", true); got.Code != 200 {
		t.Fatal("unrelated valid account blocked")
	}
}
