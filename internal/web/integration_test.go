package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"if3110.local/db-platform/db/migrations"
	"if3110.local/db-platform/internal/auth"
	"if3110.local/db-platform/internal/database"
	"if3110.local/db-platform/internal/migration"
	"if3110.local/db-platform/internal/platform"
)

func isolatedPostgresDB(t *testing.T, envVar string) (*sql.DB, *pgx.ConnConfig, string) {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv(envVar))
	if raw == "" {
		t.Skipf("set %s in the process environment to run PostgreSQL end-to-end HTTP tests", envVar)
	}
	cfg, err := pgx.ParseConfig(raw)
	if err != nil {
		t.Fatalf("invalid %s configuration", envVar)
	}
	adminDB := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = adminDB.Close() })

	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	schema := "web_e2e_" + hex.EncodeToString(suffix[:])
	if _, err := adminDB.ExecContext(context.Background(), `CREATE SCHEMA `+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatalf("could not create isolated test schema for %s", envVar)
	}
	t.Cleanup(func() {
		_, _ = adminDB.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS `+pgx.Identifier{schema}.Sanitize()+` CASCADE`)
	})

	scopedCfg := cfg.Copy()
	if scopedCfg.RuntimeParams == nil {
		scopedCfg.RuntimeParams = make(map[string]string)
	}
	scopedCfg.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*scopedCfg)
	t.Cleanup(func() { _ = db.Close() })
	return db, cfg, schema
}

type testClient struct {
	t       *testing.T
	handler http.Handler
	cookies map[string]*http.Cookie
}

func newTestClient(t *testing.T, handler http.Handler) *testClient {
	return &testClient{t: t, handler: handler, cookies: make(map[string]*http.Cookie)}
}

func (c *testClient) saveCookies(resp *http.Response) {
	for _, cookie := range resp.Cookies() {
		if cookie.MaxAge < 0 || cookie.Value == "" {
			delete(c.cookies, cookie.Name)
		} else {
			c.cookies[cookie.Name] = cookie
		}
	}
}

func (c *testClient) get(path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "http://example.com"+path, nil)
	for _, cookie := range c.cookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	c.handler.ServeHTTP(rec, req)
	c.saveCookies(rec.Result())
	return rec
}

func (c *testClient) csrfFrom(path string) string {
	c.t.Helper()
	rec := c.get(path)
	if rec.Code != http.StatusOK {
		c.t.Fatalf("GET %s returned %d, want 200", path, rec.Code)
	}
	_, token := extractCSRF(c.t, rec)
	return token
}

func (c *testClient) post(path string, form url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "http://example.com"+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://example.com")
	for _, cookie := range c.cookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	c.handler.ServeHTTP(rec, req)
	c.saveCookies(rec.Result())
	return rec
}

func extractCSRF(t *testing.T, rec *httptest.ResponseRecorder) ([]*http.Cookie, string) {
	t.Helper()
	const marker = `name="gorilla.csrf.Token" value="`
	body := rec.Body.String()
	idx := strings.Index(body, marker)
	if idx == -1 {
		t.Fatalf("CSRF token input not found in body: %s", body)
	}
	rest := body[idx+len(marker):]
	end := strings.IndexByte(rest, '"')
	if end == -1 || end == 0 {
		t.Fatalf("malformed CSRF token input in body: %s", body)
	}
	return rec.Result().Cookies(), rest[:end]
}

func TestPostgresEndToEndWebFlow(t *testing.T) {
	platformDB, _, _ := isolatedPostgresDB(t, "PLATFORM_TEST_DATABASE_URL")
	targetDB, targetCfg, targetSchema := isolatedPostgresDB(t, "TARGET_TEST_DATABASE_URL")
	if targetCfg.Password == "" {
		t.Fatal("TARGET_TEST_DATABASE_URL must use password authentication")
	}

	ctx := context.Background()
	var existingHistory bool
	if err := targetDB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname='if3110_platform')`).Scan(&existingHistory); err != nil {
		t.Fatal(err)
	}
	if existingHistory {
		targetDSN := os.Getenv("TARGET_TEST_DATABASE_URL")
		if strings.Contains(targetDSN, "target_test") || strings.Contains(targetDSN, "platform_test") {
			if _, err := targetDB.ExecContext(ctx, `DROP SCHEMA IF EXISTS if3110_platform CASCADE`); err != nil {
				t.Fatalf("could not clean existing if3110_platform in test target: %v", err)
			}
		} else {
			t.Skip("target database already contains if3110_platform schema; refusing to modify it")
		}
	}
	targetSchemaCreated := false
	t.Cleanup(func() {
		if targetSchemaCreated {
			if _, err := targetDB.ExecContext(context.Background(), `DROP SCHEMA if3110_platform CASCADE`); err != nil {
				t.Error("could not clean test-owned M1 fixture")
			}
		}
	})
	targetSchemaCreated = true
	if err := migration.EnsureSchema(ctx, targetDB); err != nil {
		t.Fatal(err)
	}
	legacySQL := "CREATE TABLE " + pgx.Identifier{targetSchema, "products"}.Sanitize() + " (id INT PRIMARY KEY, name TEXT NOT NULL);"
	if _, err := targetDB.ExecContext(ctx, `INSERT INTO if3110_platform.migration_history(version,title,sql_text,status,created_by) VALUES(1,'legacy evidence',$1,'DRAFT','legacy-user')`, legacySQL); err != nil {
		t.Fatal(err)
	}

	if err := migrations.Apply(ctx, platformDB); err != nil {
		t.Fatal(err)
	}
	authenticator := auth.NewAuthenticator(platformDB)
	if err := authenticator.EnsureInitialAdmin(ctx, "admin", "admin-secret-pass"); err != nil {
		t.Fatal(err)
	}
	sessions, err := auth.NewSessionManager(platformDB, auth.SessionConfig{SecureCookie: false})
	if err != nil {
		t.Fatal(err)
	}
	platformService := platform.NewService(platformDB)
	dbManager, err := database.NewManager(platformDB, platformService, bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer dbManager.Close()
	migrationService, err := migration.NewService(platformService, dbManager)
	if err != nil {
		t.Fatal(err)
	}
	app, err := New(Config{
		Authenticator: authenticator,
		Sessions:      sessions,
		Authorizer:    platformService,
		Platform:      platformService,
		Databases:     dbManager,
		Migrations:    migrationService,
		CSRFKey:       bytes.Repeat([]byte{7}, 32),
		SecureCookies: false,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Admin logs in with real session cookie and CSRF token.
	adminClient := newTestClient(t, app)
	loginToken := adminClient.csrfFrom("/login")
	loginResp := adminClient.post("/login", url.Values{
		"username":           {"admin"},
		"password":           {"admin-secret-pass"},
		"gorilla.csrf.Token": {loginToken},
	})
	if loginResp.Code != http.StatusSeeOther || loginResp.Header().Get("Location") != "/" {
		t.Fatalf("admin login status=%d location=%q", loginResp.Code, loginResp.Header().Get("Location"))
	}

	// 2. Admin creates viewer and editor users, groups, memberships, connection, and grants.
	usersToken := adminClient.csrfFrom("/platform/users")
	if resp := adminClient.post("/platform/users", url.Values{
		"username":           {"viewer_user"},
		"password":           {"viewer-secret-pass"},
		"gorilla.csrf.Token": {usersToken},
	}); resp.Code != http.StatusSeeOther {
		t.Fatalf("create viewer_user status=%d", resp.Code)
	}
	usersToken = adminClient.csrfFrom("/platform/users")
	if resp := adminClient.post("/platform/users", url.Values{
		"username":           {"editor_user"},
		"password":           {"editor-secret-pass"},
		"gorilla.csrf.Token": {usersToken},
	}); resp.Code != http.StatusSeeOther {
		t.Fatalf("create editor_user status=%d", resp.Code)
	}

	groupsToken := adminClient.csrfFrom("/platform/groups")
	if resp := adminClient.post("/platform/groups", url.Values{
		"name":               {"Viewers"},
		"gorilla.csrf.Token": {groupsToken},
	}); resp.Code != http.StatusSeeOther {
		t.Fatalf("create Viewers group status=%d", resp.Code)
	}
	groupsToken = adminClient.csrfFrom("/platform/groups")
	if resp := adminClient.post("/platform/groups", url.Values{
		"name":               {"Editors"},
		"gorilla.csrf.Token": {groupsToken},
	}); resp.Code != http.StatusSeeOther {
		t.Fatalf("create Editors group status=%d", resp.Code)
	}

	// Register target database connection through HTTP form.
	sslMode := "disable"
	if targetCfg.TLSConfig != nil {
		sslMode = "verify-full"
		if targetCfg.TLSConfig.InsecureSkipVerify {
			sslMode = "require"
		}
	}
	connToken := adminClient.csrfFrom("/databases/connections/new")
	connResp := adminClient.post("/databases/connections/", url.Values{
		"name":               {"Inventory Target"},
		"host":               {targetCfg.Host},
		"port":               {itoa(int(targetCfg.Port))},
		"database":           {targetCfg.Database},
		"username":           {targetCfg.User},
		"password":           {targetCfg.Password},
		"sslmode":            {sslMode},
		"gorilla.csrf.Token": {connToken},
	})
	if connResp.Code != http.StatusSeeOther {
		t.Fatalf("create connection status=%d body=%s", connResp.Code, connResp.Body.String())
	}
	connList := adminClient.get("/databases/connections/")
	if connList.Code != http.StatusOK || strings.Contains(connList.Body.String(), targetCfg.Password) {
		t.Fatalf("connections page status=%d or leaked password", connList.Code)
	}

	// Admin without group grant cannot view target database schemas.
	if resp := adminClient.get("/databases/1/schemas"); resp.Code != http.StatusForbidden {
		t.Fatalf("admin without grant GET /databases/1/schemas = %d, want 403", resp.Code)
	}

	// Assign memberships and grants (group 1 = Viewers -> user 2, level 1; group 2 = Editors -> user 3, level 2).
	g1Token := adminClient.csrfFrom("/platform/groups/1")
	if resp := adminClient.post("/platform/groups/1/members", url.Values{
		"user_id":            {"2"},
		"member":             {"true"},
		"gorilla.csrf.Token": {g1Token},
	}); resp.Code != http.StatusSeeOther {
		t.Fatalf("add viewer_user to Viewers status=%d", resp.Code)
	}
	g1Token = adminClient.csrfFrom("/platform/groups/1")
	if resp := adminClient.post("/platform/groups/1/grants", url.Values{
		"database_id":        {"1"},
		"level":              {"1"},
		"gorilla.csrf.Token": {g1Token},
	}); resp.Code != http.StatusSeeOther {
		t.Fatalf("grant View Only to Viewers status=%d", resp.Code)
	}

	g2Token := adminClient.csrfFrom("/platform/groups/2")
	if resp := adminClient.post("/platform/groups/2/members", url.Values{
		"user_id":            {"3"},
		"member":             {"true"},
		"gorilla.csrf.Token": {g2Token},
	}); resp.Code != http.StatusSeeOther {
		t.Fatalf("add editor_user to Editors status=%d", resp.Code)
	}
	g2Token = adminClient.csrfFrom("/platform/groups/2")
	if resp := adminClient.post("/platform/groups/2/grants", url.Values{
		"database_id":        {"1"},
		"level":              {"2"},
		"gorilla.csrf.Token": {g2Token},
	}); resp.Code != http.StatusSeeOther {
		t.Fatalf("grant View + Edit to Editors status=%d", resp.Code)
	}

	// 3. The editor can read M1 history, but every legacy write endpoint is closed.
	editorClient := newTestClient(t, app)
	editorLoginToken := editorClient.csrfFrom("/login")
	if resp := editorClient.post("/login", url.Values{
		"username": {"editor_user"}, "password": {"editor-secret-pass"}, "gorilla.csrf.Token": {editorLoginToken},
	}); resp.Code != http.StatusSeeOther {
		t.Fatalf("editor login status=%d", resp.Code)
	}
	legacyPath := "/databases/1/migrations"
	history := editorClient.get(legacyPath)
	if history.Code != http.StatusOK || !strings.Contains(history.Body.String(), "legacy evidence") || strings.Contains(history.Body.String(), "Buat Migration Baru") {
		t.Fatalf("legacy history status=%d or not read-only", history.Code)
	}
	editorCSRF := editorLoginToken
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, legacyPath + "/new"},
		{http.MethodPost, legacyPath},
		{http.MethodPost, legacyPath + "/1/edit"},
		{http.MethodPost, legacyPath + "/1/execute"},
		{http.MethodPost, "/databases/1/schemas/diff"},
	} {
		form := url.Values{"title": {"must not write"}, "sql_text": {"DROP TABLE products;"}, "action": {"run"}, "gorilla.csrf.Token": {editorCSRF}}
		resp := httptest.NewRecorder()
		if tc.method == http.MethodGet {
			resp = editorClient.get(tc.path)
		} else {
			resp = editorClient.post(tc.path, form)
		}
		if resp.Code != http.StatusNotFound {
			t.Fatalf("legacy mutation route %s %s = %d, want 404", tc.method, tc.path, resp.Code)
		}
	}
	var legacyCount int
	var legacyStatus, storedSQL string
	if err := targetDB.QueryRowContext(ctx, `SELECT count(*),min(status),min(sql_text) FROM if3110_platform.migration_history`).Scan(&legacyCount, &legacyStatus, &storedSQL); err != nil {
		t.Fatal(err)
	}
	if legacyCount != 1 || legacyStatus != "DRAFT" || storedSQL != legacySQL {
		t.Fatalf("M1 history changed after denied writes: count=%d status=%q", legacyCount, legacyStatus)
	}
	var productsExists bool
	if err := targetDB.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, pgx.Identifier{targetSchema, "products"}.Sanitize()).Scan(&productsExists); err != nil || productsExists {
		t.Fatalf("legacy SQL executed: products exists=%t err=%v", productsExists, err)
	}

	// 4. A viewer can still read M1 history, but has no legacy write route either.
	viewerClient := newTestClient(t, app)
	viewerLoginToken := viewerClient.csrfFrom("/login")
	if resp := viewerClient.post("/login", url.Values{
		"username": {"viewer_user"}, "password": {"viewer-secret-pass"}, "gorilla.csrf.Token": {viewerLoginToken},
	}); resp.Code != http.StatusSeeOther {
		t.Fatalf("viewer login status=%d", resp.Code)
	}
	viewerHistory := viewerClient.get(legacyPath)
	if viewerHistory.Code != http.StatusOK || !strings.Contains(viewerHistory.Body.String(), "legacy evidence") {
		t.Fatalf("viewer legacy history status=%d", viewerHistory.Code)
	}
	viewerCSRF := viewerLoginToken
	if resp := viewerClient.post(legacyPath, url.Values{"title": {"unauthorized"}, "sql_text": {"SELECT 1"}, "gorilla.csrf.Token": {viewerCSRF}}); resp.Code != http.StatusNotFound {
		t.Fatalf("viewer M1 create route status=%d, want 404", resp.Code)
	}

	// 5. Revoking the viewer grant invalidates the existing session.
	revokeToken := adminClient.csrfFrom("/platform/groups/1")
	if resp := adminClient.post("/platform/groups/1/grants", url.Values{
		"database_id": {"1"}, "level": {"0"}, "confirm": {"true"}, "gorilla.csrf.Token": {revokeToken},
	}); resp.Code != http.StatusSeeOther {
		t.Fatalf("revoke viewer grant status=%d", resp.Code)
	}
	if resp := viewerClient.get(legacyPath); resp.Code != http.StatusUnauthorized {
		t.Fatalf("revoked viewer GET history = %d, want 401", resp.Code)
	}

	// 6. Logout still invalidates an active editor session.
	logoutToken := editorClient.csrfFrom("/")
	if resp := editorClient.post("/logout", url.Values{"gorilla.csrf.Token": {logoutToken}}); resp.Code != http.StatusSeeOther {
		t.Fatalf("editor logout status=%d", resp.Code)
	}
	if resp := editorClient.get("/"); resp.Code != http.StatusSeeOther || resp.Header().Get("Location") != "/login" {
		t.Fatalf("logged-out GET / = %d location %q, want 303 to /login", resp.Code, resp.Header().Get("Location"))
	}
}
func itoa(n int) string {
	return (&url.Values{"n": {string(rune('0'))}}).Get("") + strconvItoa(n)
}

func strconvItoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}
