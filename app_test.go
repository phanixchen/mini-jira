package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
)

func TestHomeOffersLogin(t *testing.T) {
	app := newApp(provider{})
	resp, err := app.Test(httptest.NewRequest("GET", "/", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 || !strings.Contains(string(body), `href="/login"`) {
		t.Fatalf("login page: status %d, body %s, err %v", resp.StatusCode, body, err)
	}
}

func visit(t *testing.T, app *fiber.App, path string, cookies ...*http.Cookie) *http.Response {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	for _, cookie := range cookies {
		if cookie != nil {
			req.AddCookie(cookie)
		}
	}
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func startLogin(t *testing.T, app *fiber.App) (*http.Cookie, string) {
	t.Helper()
	resp := visit(t, app, "/login", nil)
	loc, err := resp.Location()
	if err != nil {
		t.Fatal(err)
	}
	q := loc.Query()
	if resp.StatusCode/100 != 3 || loc.Host != "auth.atlassian.com" || q.Get("state") == "" || q.Get("client_id") != "demo" || q.Get("redirect_uri") != callbackURL || q.Get("scope") != "read:jira-work" {
		t.Fatal("missing authorization redirect parameters")
	}
	if len(resp.Cookies()) != 1 {
		t.Fatal("expected browser session cookie")
	}
	return resp.Cookies()[0], q.Get("state")
}

func TestCallbackRequiresOriginalBrowserAndUnusedState(t *testing.T) {
	app := newApp(provider{clientID: "demo"})
	cookie, state := startLogin(t, app)
	other, _ := startLogin(t, app)
	cancel := "/oauth/callback?error=access_denied&state=" + url.QueryEscape(state)
	for _, c := range []*http.Cookie{nil, other} {
		if got := visit(t, app, cancel, c); got.StatusCode != 400 {
			t.Fatal("accepted another browser's callback")
		}
	}
	if got := visit(t, app, "/oauth/callback?code=unused&state=wrong", cookie); got.StatusCode != 400 {
		t.Fatal("accepted invalid state")
	}
	if got := visit(t, app, cancel, cookie); got.Header.Get("Location") != "/" {
		t.Fatal("cancel should return home")
	}
	if got := visit(t, app, cancel, cookie); got.StatusCode != 400 {
		t.Fatal("reused callback after cancellation")
	}
	home := visit(t, app, "/", cookie)
	body, err := io.ReadAll(home.Body)
	if err != nil || !strings.Contains(string(body), `href="/login"`) || strings.Contains(string(body), "可用的 Jira 站台") {
		t.Fatal("expected signed-out home")
	}
}

func TestProviderFailureLeavesBrowserSignedOut(t *testing.T) {
	for _, failPath := range []string{"/oauth/token", "/oauth/token/accessible-resources"} {
		t.Run(failPath, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == failPath {
					http.Error(w, "upstream detail", 503)
					return
				}
				fmt.Fprint(w, `{"access_token":"private-access","expires_in":3600}`)
			}))
			defer upstream.Close()
			app := newApp(provider{clientID: "demo", client: upstream.Client(), tokenURL: upstream.URL + "/oauth/token", resourcesURL: upstream.URL + "/oauth/token/accessible-resources"})
			cookie, state := startLogin(t, app)
			resp := visit(t, app, "/oauth/callback?code=granted&state="+url.QueryEscape(state), cookie)
			if resp.StatusCode != 502 {
				t.Fatalf("provider failure returned %d", resp.StatusCode)
			}
			for _, cookie := range resp.Cookies() {
				if cookie.Name == sessionCookie {
					t.Fatal("provider failure created a session")
				}
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil || !strings.Contains(string(body), `href="/login"`) || strings.Contains(string(body), "upstream detail") {
				t.Fatal("expected clean sign-in retry page")
			}
		})
	}
}

func TestAuthorizedBrowserSeesJiraSites(t *testing.T) {
	for _, tc := range []struct{ name, resources, want string }{
		{"sites", `[{"id":"one","name":"Team Jira","scopes":["read:jira-work"]},{"id":"two","name":"Wiki only","scopes":["read:confluence-content.all"]}]`, "Team Jira"},
		{"empty", "[]", "沒有可用的 Jira 站台"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/oauth/token":
					var form map[string]string
					if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&form) != nil || form["code"] != "granted" || form["client_secret"] != "demo-secret" || form["redirect_uri"] != callbackURL || form["grant_type"] != "authorization_code" {
						http.Error(w, "exchange rejected", 400)
						return
					}
					fmt.Fprint(w, `{"access_token":"private-access","expires_in":3600}`)
				case "/oauth/token/accessible-resources":
					if r.Header.Get("Authorization") != "Bearer private-access" {
						http.Error(w, "unauthorized", 401)
						return
					}
					fmt.Fprint(w, tc.resources)
				default:
					http.NotFound(w, r)
				}
			}))
			defer upstream.Close()
			app := newApp(provider{clientID: "demo", secret: "demo-secret", tokenURL: upstream.URL + "/oauth/token", resourcesURL: upstream.URL + "/oauth/token/accessible-resources", client: upstream.Client()})
			cookie, state := startLogin(t, app)
			jar, _ := cookiejar.New(nil)
			local, _ := url.Parse(callbackURL)
			jar.SetCookies(local, []*http.Cookie{cookie})
			loginURL := local.ResolveReference(&url.URL{Path: "/login"})
			second := visit(t, app, "/login", jar.Cookies(loginURL)...)
			jar.SetCookies(loginURL, second.Cookies())
			secondRedirect, err := second.Location()
			if err != nil {
				t.Fatal(err)
			}
			callback := visit(t, app, "/oauth/callback?code=granted&state="+url.QueryEscape(state), jar.Cookies(local)...)
			if callback.Header.Get("Location") != "/" {
				t.Fatal("expected authenticated redirect")
			}
			jar.SetCookies(local, callback.Cookies())
			homeURL := local.ResolveReference(&url.URL{Path: "/"})
			home := visit(t, app, "/", jar.Cookies(homeURL)...)
			body, err := io.ReadAll(home.Body)
			if err != nil || home.StatusCode != 200 || !strings.Contains(string(body), tc.want) || strings.Contains(string(body), "Wiki only") || strings.Contains(string(body), "private-access") {
				t.Fatalf("unexpected site page: %s", body)
			}
			secondState := secondRedirect.Query().Get("state")
			if got := visit(t, app, "/oauth/callback?code=granted&state="+url.QueryEscape(secondState), jar.Cookies(local)...); got.Header.Get("Location") != "/" {
				t.Fatal("second tab could not finish its own login")
			}
		})
	}
}
