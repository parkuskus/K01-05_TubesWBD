package web

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"if3110.local/db-platform/db/migrations"
	"if3110.local/db-platform/internal/api"
	"if3110.local/db-platform/internal/auth"
	"if3110.local/db-platform/internal/platform"
)

// Exercise real TLS termination, HTTP forwarding, cookie storage and PostgreSQL
// sessions. This fixture is local; it does not install a production proxy.
func TestPostgresHTTPSProxySecurity(t *testing.T) {
	db, _, _ := isolatedPostgresDB(t, "PLATFORM_TEST_DATABASE_URL")
	ctx := context.Background()
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	authenticator := auth.NewAuthenticator(db)
	if err := authenticator.EnsureInitialAdmin(ctx, "ProxyAdmin", "proxy-admin-fixture"); err != nil {
		t.Fatal(err)
	}
	admin, err := authenticator.Authenticate(ctx, "ProxyAdmin", "proxy-admin-fixture")
	if err != nil {
		t.Fatal(err)
	}
	service := platform.NewService(db)
	if _, err := service.CreateUser(ctx, admin, "ProxyMember", "proxy-member-fixture"); err != nil {
		t.Fatal(err)
	}
	sessions, err := auth.NewSessionManager(db, auth.SessionConfig{SecureCookie: true})
	if err != nil {
		t.Fatal(err)
	}
	authAPI, err := api.NewAuthHandler(api.AuthConfig{Authenticator: authenticator, Sessions: sessions})
	if err != nil {
		t.Fatal(err)
	}
	platformAPI, err := api.NewPlatformHandler(service, service, sessions)
	if err != nil {
		t.Fatal(err)
	}
	routes := http.NewServeMux()
	routes.Handle("/api/v1/users", platformAPI)
	routes.Handle("/api/v1/groups", platformAPI)
	routes.Handle("/api/", authAPI)
	backend := httptest.NewUnstartedServer(nil)
	upstream, _ := url.Parse("http://" + backend.Listener.Addr().String())
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	director := proxy.Director
	proxy.Director = func(r *http.Request) {
		director(r)
		r.Host = upstream.Host // As with Next rewrites, the API sees its internal host.
	}
	edge := httptest.NewTLSServer(proxy)
	defer edge.Close()
	// Avoid the browser/Go Secure-cookie exception for literal localhost. DNS
	// stays untouched: transports below dial only the test's loopback listeners.
	origin := strings.Replace(edge.URL, "127.0.0.1", "workspace.test", 1)
	handler, err := New(Config{Authenticator: authenticator, Sessions: sessions, API: routes,
		APIOnly: true, SecureCookies: true, CSRFKey: []byte("01234567890123456789012345678901"), FrontendOrigins: []string{origin}})
	if err != nil {
		t.Fatal(err)
	}
	backend.Config.Handler = handler
	backend.Start()
	defer backend.Close()
	newClient := func(t *testing.T) *http.Client {
		// httptest.Server.Client returns a shared client. Keep each jar separate
		// while reusing the transport that trusts only this fixture's certificate.
		transport := edge.Client().Transport.(*http.Transport).Clone()
		transport.TLSClientConfig.ServerName = "127.0.0.1"
		transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, edge.Listener.Addr().String())
		}
		t.Cleanup(transport.CloseIdleConnections)
		client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
		client.Jar, err = cookiejar.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		return client
	}
	client := newClient(t)
	var token string
	request := func(t *testing.T, client *http.Client, method, path, body string, headers map[string]string, want int) (*http.Response, []byte) {
		t.Helper()
		r, err := http.NewRequest(method, origin+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", origin)
		r.Header.Set("X-CSRF-Token", token)
		for key, value := range headers {
			r.Header.Set(key, value)
		}
		response, err := client.Do(r)
		if err != nil {
			t.Fatal("local HTTPS request failed", err)
		}
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != want || response.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s status=%d want=%d read_error=%v", method, path, response.StatusCode, want, err)
		}
		return response, data
	}
	checkCookie := func(t *testing.T, response *http.Response, name string) *http.Cookie {
		t.Helper()
		var last *http.Cookie
		for _, cookie := range response.Cookies() {
			if cookie.Name == name {
				if !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" || cookie.Domain != "" {
					t.Fatal("proxy lost cookie security attributes")
				}
				last = cookie // Session refresh can precede logout's deletion cookie.
			}
		}
		if last == nil {
			t.Fatalf("missing %s cookie", name)
		}
		return last
	}
	bootstrap := func(t *testing.T, client *http.Client) {
		t.Helper()
		response, data := request(t, client, "GET", "/api/v1/csrf", "", nil, 200)
		checkCookie(t, response, "_gorilla_csrf")
		var body struct {
			Data struct {
				Token string `json:"csrf_token"`
			} `json:"data"`
		}
		if json.Unmarshal(data, &body) != nil || body.Data.Token == "" {
			t.Fatal("missing CSRF bootstrap through TLS proxy")
		}
		token = body.Data.Token
	}
	bootstrap(t, client)
	request(t, client, "GET", "/api/v1/auth/me", "", nil, 401)
	login, _ := request(t, client, "POST", "/api/v1/auth/login", `{"username":"ProxyAdmin","password":"proxy-admin-fixture"}`, nil, 200)
	replay := *checkCookie(t, login, auth.DefaultSessionCookie)
	t.Run("session survives a new HTTP client", func(t *testing.T) {
		reloaded := newClient(t)
		reloaded.Jar = client.Jar
		request(t, reloaded, "GET", "/api/v1/auth/me", "", nil, 200)
	})
	t.Run("secure cookies are not sent to plaintext", func(t *testing.T) {
		plaintext, _ := url.Parse(strings.Replace(origin, "https:", "http:", 1))
		if len(client.Jar.Cookies(plaintext)) != 0 {
			t.Fatal("Secure cookie available over plaintext HTTP")
		}
		transport := client.Transport.(*http.Transport).Clone()
		transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, backend.Listener.Addr().String())
		}
		defer transport.CloseIdleConnections()
		// Select cookies through the same jar, without letting the plaintext
		// response replace the HTTPS client's CSRF cookie during this probe.
		httpClient := &http.Client{Transport: transport, Timeout: 5 * time.Second}
		probe, err := http.NewRequest("GET", plaintext.String()+"/api/v1/auth/me", nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, cookie := range client.Jar.Cookies(plaintext) {
			probe.AddCookie(cookie)
		}
		response, err := httpClient.Do(probe)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode != 401 {
			t.Fatal("plaintext request reused HTTPS session")
		}
	})
	for name, headers := range map[string]map[string]string{
		"missing token":              {"X-CSRF-Token": ""},
		"invalid token":              {"X-CSRF-Token": "invalid"},
		"foreign origin":             {"Origin": "https://attacker.example"},
		"HTTP downgrade":             {"Origin": strings.Replace(origin, "https:", "http:", 1)},
		"spoofed forwarding headers": {"Origin": "https://attacker.example", "X-Forwarded-Proto": "https", "X-Forwarded-Host": "attacker.example", "Forwarded": "proto=https;host=attacker.example", "Sec-Fetch-Site": "same-origin"},
		"missing origin and referer": {"Origin": "", "Referer": ""},
	} {
		t.Run(name, func(t *testing.T) {
			request(t, client, "POST", "/api/v1/groups", `{"name":"must-not-exist"}`, headers, 403)
		})
	}
	var rejectedMutations int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM groups WHERE name='must-not-exist'`).Scan(&rejectedMutations); err != nil || rejectedMutations != 0 {
		t.Fatal("rejected CSRF request changed PostgreSQL state", err)
	}
	request(t, client, "POST", "/api/v1/groups", `{"name":"allowed-through-proxy"}`, nil, 201)
	t.Run("logout revokes session and rejects replay", func(t *testing.T) {
		response, _ := request(t, client, "POST", "/api/v1/auth/logout", "", nil, 204)
		if checkCookie(t, response, auth.DefaultSessionCookie).MaxAge >= 0 {
			t.Fatal("logout did not expire cookie")
		}
		request(t, client, "GET", "/api/v1/auth/me", "", nil, 401)
		request(t, newClient(t), "GET", "/api/v1/auth/me", "", map[string]string{"Cookie": replay.Name + "=" + replay.Value}, 401)
	})
	t.Run("non-admin remains forbidden through proxy", func(t *testing.T) {
		member := newClient(t)
		bootstrap(t, member)
		request(t, member, "POST", "/api/v1/auth/login", `{"username":"ProxyMember","password":"proxy-member-fixture"}`, nil, 200)
		request(t, member, "GET", "/api/v1/users", "", nil, 403)
		request(t, member, "POST", "/api/v1/groups", `{"name":"member-must-not-create"}`, nil, 403)
	})
	t.Run("forwarded IP cannot bypass account login limit", func(t *testing.T) {
		anonymous := newClient(t)
		bootstrap(t, anonymous)
		for attempt := 0; attempt < 11; attempt++ {
			want := 401
			if attempt == 10 {
				want = 429
			}
			request(t, anonymous, "POST", "/api/v1/auth/login", `{"username":"MissingAccount","password":"wrong-fixture"}`, map[string]string{"X-Forwarded-For": "192.0.2." + strconv.Itoa(attempt+1)}, want)
		}
	})
}
