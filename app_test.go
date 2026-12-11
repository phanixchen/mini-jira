package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
)

func TestHomeOffersLogin(t *testing.T) {
	app := newApp(provider{}, "")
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
	if resp.StatusCode/100 != 3 || loc.Host != "auth.atlassian.com" || q.Get("state") == "" || q.Get("client_id") != "demo" || q.Get("redirect_uri") != callbackURL || q.Get("scope") != oauthScope {
		t.Fatal("missing authorization redirect parameters")
	}
	if len(resp.Cookies()) != 1 {
		t.Fatal("expected browser session cookie")
	}
	return resp.Cookies()[0], q.Get("state")
}

func TestCallbackRequiresOriginalBrowserAndUnusedState(t *testing.T) {
	app := newApp(provider{clientID: "demo"}, "")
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
	for _, failPath := range []string{"/oauth/token", "/me", "/oauth/token/accessible-resources"} {
		t.Run(failPath, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == failPath {
					http.Error(w, "upstream detail", 503)
					return
				}
				switch r.URL.Path {
				case "/oauth/token":
					fmt.Fprint(w, `{"access_token":"private-access","expires_in":3600}`)
				case "/me":
					fmt.Fprint(w, `{"account_id":"acct-1"}`)
				default:
					fmt.Fprint(w, `[]`)
				}
			}))
			defer upstream.Close()
			app := newApp(provider{clientID: "demo", client: upstream.Client(), tokenURL: upstream.URL + "/oauth/token", meURL: upstream.URL + "/me", resourcesURL: upstream.URL + "/oauth/token/accessible-resources"}, "")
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
				case "/me":
					if r.Header.Get("Authorization") != "Bearer private-access" {
						http.Error(w, "unauthorized", 401)
						return
					}
					fmt.Fprint(w, `{"account_id":"acct-1"}`)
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
			app := newApp(provider{clientID: "demo", secret: "demo-secret", tokenURL: upstream.URL + "/oauth/token", meURL: upstream.URL + "/me", resourcesURL: upstream.URL + "/oauth/token/accessible-resources", client: upstream.Client()}, "")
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

func postForm(t *testing.T, app *fiber.App, path string, form url.Values, cookies ...*http.Cookie) *http.Response {
	t.Helper()
	req := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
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

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func signIn(t *testing.T, app *fiber.App, code string) *http.Cookie {
	t.Helper()
	cookie, state := startLogin(t, app)
	cb := visit(t, app, "/oauth/callback?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(state), cookie)
	if cb.Header.Get("Location") != "/" {
		t.Fatalf("expected redirect to /, got %d %q", cb.StatusCode, cb.Header.Get("Location"))
	}
	for _, c := range cb.Cookies() {
		if c.Name == sessionCookie {
			return c
		}
	}
	t.Fatal("missing session cookie after login")
	return nil
}

func newScopeTestApp(upstream *httptest.Server, dataDir string) *fiber.App {
	return newApp(provider{
		clientID:     "demo",
		secret:       "demo-secret",
		tokenURL:     upstream.URL + "/oauth/token",
		meURL:        upstream.URL + "/me",
		resourcesURL: upstream.URL + "/oauth/token/accessible-resources",
		jiraBaseURL:  upstream.URL + "/ex/jira",
		client:       upstream.Client(),
	}, dataDir)
}

func TestSelectSiteProjectAndBoardSequentially(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","scopes":["read:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			if r.URL.Query().Get("projectKeyOrId") != "100" {
				http.Error(w, "unexpected board query", 400)
				return
			}
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"},{"id":11,"name":"Alpha Kanban","type":"kanban"},{"id":12,"name":"Team Simple","type":"simple"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())

	sess := signIn(t, app, "granted")

	// 1. Select site -> shows site name and project selector, no board selected yet
	resp := postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	if resp.StatusCode/100 != 3 || resp.Header.Get("Location") != "/" {
		t.Fatalf("select site: status %d loc %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	body := readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(body, "Alpha Site") || !strings.Contains(body, "Alpha Project") {
		t.Fatalf("expected site and project selector, got:\n%s", body)
	}

	// 2. Select project -> stays in "project selected, board not selected" state with Scrum board selector (excluding Kanban)
	resp = postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	if resp.StatusCode/100 != 3 || resp.Header.Get("Location") != "/" {
		t.Fatalf("select project: status %d loc %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	body = readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(body, "Alpha Site") || !strings.Contains(body, "Alpha Project") || !strings.Contains(body, "Alpha Scrum") || !strings.Contains(body, "Team Simple") || !strings.Contains(body, "尚未選擇 Board") {
		t.Fatalf("expected project selected without board + scrum/simple selector, got:\n%s", body)
	}
	if strings.Contains(body, "Alpha Kanban") {
		t.Fatalf("kanban board should not be offered:\n%s", body)
	}

	// 3. Select Scrum board -> shows all three names and no longer shows unselected state
	resp = postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)
	if resp.StatusCode/100 != 3 || resp.Header.Get("Location") != "/" {
		t.Fatalf("select board: status %d loc %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	body = readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(body, "Alpha Site") || !strings.Contains(body, "Alpha Project") || !strings.Contains(body, "Alpha Scrum") || strings.Contains(body, "尚未選擇 Board") {
		t.Fatalf("expected all three scope names active, got:\n%s", body)
	}
}

func TestRestoreSitePreferencesAcrossSwitchRestartAndAccount(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			var form map[string]string
			_ = json.NewDecoder(r.Body).Decode(&form)
			if form["code"] == "acct-2" {
				fmt.Fprint(w, `{"access_token":"tok-2","expires_in":3600}`)
				return
			}
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			if r.Header.Get("Authorization") == "Bearer tok-2" {
				fmt.Fprint(w, `{"account_id":"acct-2"}`)
				return
			}
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Site A","scopes":["read:jira-work"]},{"id":"site-b","name":"Site B","scopes":["read:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"pa1","key":"PA1","name":"Project A1"},{"id":"pa2","key":"PA2","name":"Project A2"}]}`)
		case "/ex/jira/site-b/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"pb1","key":"PB1","name":"Project B1"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			if r.URL.Query().Get("projectKeyOrId") == "pa1" {
				fmt.Fprint(w, `{"values":[{"id":101,"name":"Board A1","type":"scrum"}]}`)
				return
			}
			fmt.Fprint(w, `{"values":[{"id":102,"name":"Board A2","type":"scrum"}]}`)
		case "/ex/jira/site-b/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":201,"name":"Board B1","type":"scrum"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	dataDir := t.TempDir()
	app := newScopeTestApp(upstream, dataDir)
	sess := signIn(t, app, "acct-1")

	// Configure Site A -> Project A1 -> Board A1
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"pa1"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"101"}}, sess)

	// Switch to Site B -> clears old scope (no Project A1 / Board A1), then select Project B1 -> Board B1
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-b"}}, sess)
	body := readBody(t, visit(t, app, "/", sess))
	if strings.Contains(body, "Project A1") || strings.Contains(body, "Board A1") || !strings.Contains(body, "Project B1") {
		t.Fatalf("switching to Site B should clear Site A scope, got:\n%s", body)
	}
	postForm(t, app, "/scope/project", url.Values{"project_id": {"pb1"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"201"}}, sess)

	// Switch back to Site A -> restores Project A1 and Board A1, clears Site B scope
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	body = readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(body, "Site A") || !strings.Contains(body, "Project A1") || !strings.Contains(body, "Board A1") || strings.Contains(body, "Project B1") || strings.Contains(body, "Board B1") || strings.Contains(body, "尚未選擇 Board") {
		t.Fatalf("switching back to Site A should restore A preferences, got:\n%s", body)
	}

	// Simulate app restart with same dataDir -> signing in restores Site A + Project A1 + Board A1
	restarted := newScopeTestApp(upstream, dataDir)
	sess2 := signIn(t, restarted, "acct-1")
	body = readBody(t, visit(t, restarted, "/", sess2))
	if !strings.Contains(body, "Site A") || !strings.Contains(body, "Project A1") || !strings.Contains(body, "Board A1") || strings.Contains(body, "尚未選擇 Board") {
		t.Fatalf("restarted app should restore Site A preferences, got:\n%s", body)
	}

	// Another account on same machine does NOT inherit acct-1 preferences
	otherSess := signIn(t, restarted, "acct-2")
	body = readBody(t, visit(t, restarted, "/", otherSess))
	if !strings.Contains(body, "尚未選擇站台") || strings.Contains(body, "Project A1") || strings.Contains(body, "Board A1") {
		t.Fatalf("different account should start with clean preferences, got:\n%s", body)
	}
}

func TestChangingBoardIsolatesOtherProjectsAndSites(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Site A","scopes":["read:jira-work"]},{"id":"site-b","name":"Site B","scopes":["read:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"pa1","key":"PA1","name":"Project A1"},{"id":"pa2","key":"PA2","name":"Project A2"}]}`)
		case "/ex/jira/site-b/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"pb1","key":"PB1","name":"Project B1"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			if r.URL.Query().Get("projectKeyOrId") == "pa1" {
				fmt.Fprint(w, `{"values":[{"id":101,"name":"Board A1 Old","type":"scrum"},{"id":103,"name":"Board A1 New","type":"scrum"}]}`)
				return
			}
			fmt.Fprint(w, `{"values":[{"id":102,"name":"Board A2","type":"scrum"}]}`)
		case "/ex/jira/site-b/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":201,"name":"Board B1","type":"scrum"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())

	sess := signIn(t, app, "granted")

	// Set initial preferences across Site A (pa1, pa2) and Site B (pb1)
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"pa1"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"101"}}, sess)

	postForm(t, app, "/scope/project", url.Values{"project_id": {"pa2"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"102"}}, sess)

	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-b"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"pb1"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"201"}}, sess)

	// Switch to Site A -> Project A1 -> replace Board 101 with Board 103
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"pa1"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"103"}}, sess)

	// Project A2 still remembers Board A2
	postForm(t, app, "/scope/project", url.Values{"project_id": {"pa2"}}, sess)
	body := readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(body, "Project A2") || !strings.Contains(body, "Board A2") || strings.Contains(body, "Board A1 New") {
		t.Fatalf("Project A2 should keep Board A2, got:\n%s", body)
	}

	// Project A1 remembers the updated Board A1 New
	postForm(t, app, "/scope/project", url.Values{"project_id": {"pa1"}}, sess)
	body = readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(body, "Project A1") || !strings.Contains(body, "Board A1 New") || strings.Contains(body, "Board A2") {
		t.Fatalf("Project A1 should restore Board A1 New, got:\n%s", body)
	}

	// Site B still remembers Project B1 and Board B1
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-b"}}, sess)
	body = readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(body, "Site B") || !strings.Contains(body, "Project B1") || !strings.Contains(body, "Board B1") {
		t.Fatalf("Site B should keep Project B1 and Board B1, got:\n%s", body)
	}
}

func TestStalePreferencesFallBackToSelectorAndInvalidScopeRejected(t *testing.T) {
	boardRemoved := false
	projectRemoved := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Site A","scopes":["read:jira-work"]},{"id":"site-b","name":"Site B","scopes":["read:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			if projectRemoved {
				fmt.Fprint(w, `{"values":[{"id":"pa2","key":"PA2","name":"Project A2"}]}`)
				return
			}
			fmt.Fprint(w, `{"values":[{"id":"pa1","key":"PA1","name":"Project A1"},{"id":"pa2","key":"PA2","name":"Project A2"}]}`)
		case "/ex/jira/site-b/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"pb1","key":"PB1","name":"Project B1"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			if boardRemoved {
				fmt.Fprint(w, `{"values":[{"id":109,"name":"Replacement Board","type":"scrum"}]}`)
				return
			}
			fmt.Fprint(w, `{"values":[{"id":101,"name":"Board A1","type":"scrum"}]}`)
		case "/ex/jira/site-b/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":201,"name":"Board B1","type":"scrum"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())

	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"pa1"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"101"}}, sess)

	// Reject out-of-scope submissions without corrupting current scope
	if resp := postForm(t, app, "/scope/site", url.Values{"site_id": {"unknown-site"}}, sess); resp.StatusCode != 400 {
		t.Fatalf("expected 400 for invalid site, got %d", resp.StatusCode)
	}
	if resp := postForm(t, app, "/scope/project", url.Values{"project_id": {"pb1"}}, sess); resp.StatusCode != 400 {
		t.Fatalf("expected 400 for cross-site project, got %d", resp.StatusCode)
	}
	if resp := postForm(t, app, "/scope/board", url.Values{"board_id": {"201"}}, sess); resp.StatusCode != 400 {
		t.Fatalf("expected 400 for cross-project board, got %d", resp.StatusCode)
	}

	// Switch to Site B, then remove Board 101 from Site A -> switching back to A restores Project A1 and shows Board selector
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-b"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"pb1"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"201"}}, sess)

	boardRemoved = true
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	body := readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(body, "Project A1") || !strings.Contains(body, "尚未選擇 Board") || !strings.Contains(body, "Replacement Board") || strings.Contains(body, "Board A1") || strings.Contains(body, "Board B1") {
		t.Fatalf("expected stale board to fall back to board selector, got:\n%s", body)
	}

	// Remove Project A1 from Site A -> switching back to A clears old project/board and shows project selector
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-b"}}, sess)
	projectRemoved = true
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	body = readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(body, "尚未選擇專案") || !strings.Contains(body, "Project A2") || strings.Contains(body, "Project A1") || strings.Contains(body, "Project B1") {
		t.Fatalf("expected stale project to fall back to project selector, got:\n%s", body)
	}
}

func TestSiteSwitchSurfacesBoardFetchError(t *testing.T) {
	failSiteABoards := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Site A","scopes":["read:jira-work"]},{"id":"site-b","name":"Site B","scopes":["read:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"pa1","key":"PA1","name":"Project A1"}]}`)
		case "/ex/jira/site-b/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"pb1","key":"PB1","name":"Project B1"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			if failSiteABoards {
				http.Error(w, "board api down", 503)
				return
			}
			fmt.Fprint(w, `{"values":[{"id":101,"name":"Board A1","type":"scrum"}]}`)
		case "/ex/jira/site-b/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":201,"name":"Board B1","type":"scrum"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"pa1"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"101"}}, sess)

	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-b"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"pb1"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"201"}}, sess)

	failSiteABoards = true
	resp := postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	body := readBody(t, resp)
	if resp.StatusCode != 502 || !strings.Contains(body, "無法取得該專案的 Scrum Board 清單") || !strings.Contains(body, "Project A1") || strings.Contains(body, "Project B1") || strings.Contains(body, "Board B1") {
		t.Fatalf("expected 502 board error with Site A cleared from Site B, got status %d:\n%s", resp.StatusCode, body)
	}
}

func TestCreateUnscheduledIssueWithoutBoard(t *testing.T) {
	var createdSite string
	var createdBody map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/api/3/issue/createmeta/100/issuetypes":
			fmt.Fprint(w, `{"issueTypes":[{"id":"10001","name":"Story","subtask":false},{"id":"10002","name":"Sub-task","subtask":true}]}`)
		case "/ex/jira/site-a/rest/api/3/issue/createmeta/100/issuetypes/10001":
			fmt.Fprint(w, `{"fields":[
				{"fieldId":"summary","name":"Summary","required":true,"schema":{"type":"string","system":"summary"}},
				{"fieldId":"description","name":"Description","required":false,"schema":{"type":"doc","system":"description"}},
				{"fieldId":"assignee","name":"Assignee","required":false,"schema":{"type":"user","system":"assignee"}},
				{"fieldId":"priority","name":"Priority","required":false,"schema":{"type":"priority","system":"priority"},"allowedValues":[{"id":"2","name":"High"},{"id":"3","name":"Medium"}]},
				{"fieldId":"customfield_10016","name":"Story Points","required":false,"schema":{"type":"number","custom":"com.atlassian.jira.plugin.system.customfieldtypes:float"}}
			]}`)
		case "/ex/jira/site-a/rest/api/3/user/assignable/search":
			fmt.Fprint(w, `[{"accountId":"u-1","displayName":"Alice"}]`)
		case "/ex/jira/site-a/rest/api/3/issue":
			if r.Method != "POST" {
				http.Error(w, "method not allowed", 405)
				return
			}
			createdSite = "site-a"
			if err := json.NewDecoder(r.Body).Decode(&createdBody); err != nil {
				http.Error(w, "bad json", 400)
				return
			}
			w.WriteHeader(201)
			fmt.Fprint(w, `{"id":"999","key":"ALP-42"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")

	// Select site and project, leave board unselected
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)

	homeBody := readBody(t, visit(t, app, "/issues/new", sess))
	if !strings.Contains(homeBody, "尚未選擇 Board") || !strings.Contains(homeBody, "Story") || !strings.Contains(homeBody, "Alice") || !strings.Contains(homeBody, "High") {
		t.Fatalf("expected create form with issue type and fields while board unselected, got:\n%s", homeBody)
	}
	if strings.Contains(homeBody, "Sub-task") {
		t.Fatalf("subtask issue type should not be offered:\n%s", homeBody)
	}

	// Create an unscheduled issue
	resp := postForm(t, app, "/issues", url.Values{
		"site_id":      {"site-a"},
		"project_id":   {"100"},
		"issue_type":   {"10001"},
		"summary":      {"Fix login redirect"},
		"description":  {"Line 1\nLine 2"},
		"assignee":     {"u-1"},
		"priority":     {"2"},
		"story_points": {"5"},
	}, sess)
	body := readBody(t, resp)
	if resp.StatusCode != 200 || !strings.Contains(body, "ALP-42") || !strings.Contains(body, `href="https://alpha.atlassian.net/browse/ALP-42"`) {
		t.Fatalf("expected created issue key and Jira link, got status %d:\n%s", resp.StatusCode, body)
	}

	if createdSite != "site-a" || createdBody == nil {
		t.Fatalf("expected POST to site-a issue endpoint, got site=%q body=%v", createdSite, createdBody)
	}
	fields, _ := createdBody["fields"].(map[string]any)
	proj, _ := fields["project"].(map[string]any)
	it, _ := fields["issuetype"].(map[string]any)
	assignee, _ := fields["assignee"].(map[string]any)
	priority, _ := fields["priority"].(map[string]any)
	if proj["id"] != "100" || it["id"] != "10001" || fields["summary"] != "Fix login redirect" || assignee["accountId"] != "u-1" || priority["id"] != "2" || fields["customfield_10016"] != float64(5) {
		t.Fatalf("unexpected Jira create payload fields: %#v", fields)
	}
	if _, hasDesc := fields["description"].(map[string]any); !hasDesc {
		t.Fatalf("expected ADF description object, got: %#v", fields["description"])
	}
}

func TestCreateFormRespectsIssueTypeFieldsAndSpecialRequiredFields(t *testing.T) {
	var createdFields map[string]any
	createCalls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[]}`)
		case "/ex/jira/site-a/rest/api/3/issue/createmeta/100/issuetypes":
			fmt.Fprint(w, `{"issueTypes":[{"id":"10003","name":"Bug","subtask":false},{"id":"10004","name":"Incident","subtask":false}]}`)
		case "/ex/jira/site-a/rest/api/3/issue/createmeta/100/issuetypes/10003":
			fmt.Fprint(w, `{"fields":[
				{"fieldId":"summary","name":"Summary","required":true,"schema":{"type":"string","system":"summary"}},
				{"fieldId":"priority","name":"Priority","required":false,"schema":{"type":"priority","system":"priority"},"allowedValues":[{"id":"1","name":"Highest"}]}
			]}`)
		case "/ex/jira/site-a/rest/api/3/issue/createmeta/100/issuetypes/10004":
			fmt.Fprint(w, `{"fields":[
				{"fieldId":"summary","name":"Summary","required":true,"schema":{"type":"string","system":"summary"}},
				{"fieldId":"customfield_99999","name":"Root Cause","required":true,"hasDefaultValue":false,"schema":{"type":"string"}}
			]}`)
		case "/ex/jira/site-a/rest/api/3/issue":
			createCalls++
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			createdFields, _ = payload["fields"].(map[string]any)
			w.WriteHeader(201)
			fmt.Fprint(w, `{"id":"1000","key":"ALP-43"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)

	// Bug omits description and story_points in UI and strips them on submit
	bugPage := readBody(t, visit(t, app, "/?issue_type=10003", sess))
	if strings.Contains(bugPage, `name="story_points"`) || strings.Contains(bugPage, `name="description"`) {
		t.Fatalf("Bug form should not render unavailable fields:\n%s", bugPage)
	}
	resp := postForm(t, app, "/issues", url.Values{
		"site_id":      {"site-a"},
		"project_id":   {"100"},
		"issue_type":   {"10003"},
		"summary":      {"Crash on empty input"},
		"description":  {"should be ignored"},
		"story_points": {"8"},
		"priority":     {"1"},
	}, sess)
	if resp.StatusCode != 200 || createCalls != 1 {
		t.Fatalf("expected Bug create success, got status %d calls %d", resp.StatusCode, createCalls)
	}
	if _, hasDesc := createdFields["description"]; hasDesc {
		t.Fatalf("unsupported description should not be sent to Jira: %#v", createdFields)
	}
	if _, hasPts := createdFields["customfield_10016"]; hasPts {
		t.Fatalf("unsupported story points should not be sent to Jira: %#v", createdFields)
	}

	// Incident with special required field shows Jira create link and blocks direct submit
	incPage := readBody(t, visit(t, app, "/?issue_type=10004", sess))
	if !strings.Contains(incPage, "Root Cause") || !strings.Contains(incPage, `href="https://alpha.atlassian.net/secure/CreateIssue!default.jspa"`) {
		t.Fatalf("expected special required field notice and Jira create link, got:\n%s", incPage)
	}
	resp = postForm(t, app, "/issues", url.Values{
		"site_id":    {"site-a"},
		"project_id": {"100"},
		"issue_type": {"10004"},
		"summary":    {"Outage"},
	}, sess)
	if resp.StatusCode != 400 || createCalls != 1 {
		t.Fatalf("expected 400 without calling Jira for special required fields, got status %d calls %d", resp.StatusCode, createCalls)
	}
}

func TestCreateIssueRejectsOutOfScopeAndSurfacesJiraErrors(t *testing.T) {
	writeCalls := 0
	jiraStatus := 400
	jiraResp := `{"errors":{"summary":"Summary is too long"}}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]},{"id":"site-b","name":"Beta Site","url":"https://beta.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[]}`)
		case "/ex/jira/site-a/rest/api/3/issue/createmeta/100/issuetypes":
			fmt.Fprint(w, `{"issueTypes":[{"id":"10001","name":"Story","subtask":false}]}`)
		case "/ex/jira/site-a/rest/api/3/issue/createmeta/100/issuetypes/10001":
			fmt.Fprint(w, `{"fields":[{"fieldId":"summary","name":"Summary","required":true,"schema":{"type":"string","system":"summary"}}]}`)
		case "/ex/jira/site-a/rest/api/3/issue", "/ex/jira/site-b/rest/api/3/issue":
			writeCalls++
			w.WriteHeader(jiraStatus)
			fmt.Fprint(w, jiraResp)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)

	// Out-of-scope site or project must not send any write to Jira
	for _, form := range []url.Values{
		{"site_id": {"site-b"}, "project_id": {"100"}, "issue_type": {"10001"}, "summary": {"Bad site"}},
		{"site_id": {"site-a"}, "project_id": {"999"}, "issue_type": {"10001"}, "summary": {"Bad project"}},
		{"site_id": {"site-a"}, "project_id": {"100"}, "issue_type": {"99999"}, "summary": {"Bad type"}},
	} {
		resp := postForm(t, app, "/issues", form, sess)
		if resp.StatusCode != 400 {
			t.Fatalf("expected 400 for %v, got %d", form, resp.StatusCode)
		}
	}
	if writeCalls != 0 {
		t.Fatalf("expected zero Jira writes for out-of-scope submits, got %d", writeCalls)
	}

	// Jira 400 field error surfaces on form without showing success
	resp := postForm(t, app, "/issues", url.Values{
		"site_id":    {"site-a"},
		"project_id": {"100"},
		"issue_type": {"10001"},
		"summary":    {"Too long summary"},
	}, sess)
	body := readBody(t, resp)
	if resp.StatusCode != 400 || !strings.Contains(body, "Summary is too long") || !strings.Contains(body, "Too long summary") || strings.Contains(body, "已建立") {
		t.Fatalf("expected Jira 400 error on form without success, got status %d:\n%s", resp.StatusCode, body)
	}

	// Jira 403 permission error surfaces on form without showing success
	jiraStatus = 403
	jiraResp = `{"errorMessages":["You do not have permission to create issues in this project."]}`
	resp = postForm(t, app, "/issues", url.Values{
		"site_id":    {"site-a"},
		"project_id": {"100"},
		"issue_type": {"10001"},
		"summary":    {"No permission"},
	}, sess)
	body = readBody(t, resp)
	if resp.StatusCode != 403 || !strings.Contains(body, "You do not have permission") || strings.Contains(body, "已建立") {
		t.Fatalf("expected Jira 403 error on form without success, got status %d:\n%s", resp.StatusCode, body)
	}
}

func TestCreateFormHandlesReadOnlySitePaginatedMetaAndRequiredFields(t *testing.T) {
	writeCalls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-ro","name":"ReadOnly Site","url":"https://ro.atlassian.net","scopes":["read:jira-work"]},{"id":"site-rw","name":"RW Site","url":"https://rw.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-ro/rest/api/3/project/search", "/ex/jira/site-rw/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-ro/rest/agile/1.0/board", "/ex/jira/site-rw/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[]}`)
		case "/ex/jira/site-rw/rest/api/3/issue/createmeta/100/issuetypes":
			fmt.Fprint(w, `{"issueTypes":[{"id":"10001","name":"Story","subtask":false}]}`)
		case "/ex/jira/site-rw/rest/api/3/issue/createmeta/100/issuetypes/10001":
			if r.URL.Query().Get("startAt") == "0" {
				fmt.Fprint(w, `{"isLast":false,"fields":[
					{"fieldId":"summary","name":"Summary","required":true,"schema":{"type":"string","system":"summary"}},
					{"fieldId":"labels","name":"Labels","required":false,"schema":{"type":"array"},"allowedValues":["backend","frontend"]}
				]}`)
				return
			}
			fmt.Fprint(w, `{"isLast":true,"fields":[
				{"fieldId":"priority","name":"Priority","required":true,"hasDefaultValue":false,"schema":{"type":"priority","system":"priority"},"allowedValues":[{"id":"2","name":"High"}]},
				{"fieldId":"customfield_10016","name":"Story Points","required":false,"schema":{"type":"number"}}
			]}`)
		case "/ex/jira/site-ro/rest/api/3/issue", "/ex/jira/site-rw/rest/api/3/issue":
			writeCalls++
			w.WriteHeader(201)
			fmt.Fprint(w, `{"id":"1001","key":"ALP-44"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")

	// Read-only site hides submit form and blocks POST /issues with 403
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-ro"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	roPage := readBody(t, visit(t, app, "/issues/new", sess))
	if !strings.Contains(roPage, "write:jira-work") || strings.Contains(roPage, `action="/issues"`) {
		t.Fatalf("read-only site should hide create form and explain permission, got:\n%s", roPage)
	}
	if resp := postForm(t, app, "/issues", url.Values{"site_id": {"site-ro"}, "project_id": {"100"}, "issue_type": {"10001"}, "summary": {"Blocked"}}, sess); resp.StatusCode != 403 {
		t.Fatalf("expected 403 for read-only site, got %d", resp.StatusCode)
	}

	// Writable site with paginated createmeta + string allowedValues loads page 2 fields and enforces required priority
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-rw"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	rwPage := readBody(t, visit(t, app, "/issues/new", sess))
	if !strings.Contains(rwPage, `name="story_points"`) || !strings.Contains(rwPage, "High") {
		t.Fatalf("expected page 2 fields (priority & story_points) to load cleanly, got:\n%s", rwPage)
	}
	resp := postForm(t, app, "/issues", url.Values{
		"site_id":    {"site-rw"},
		"project_id": {"100"},
		"issue_type": {"10001"},
		"summary":    {"Missing priority"},
	}, sess)
	if resp.StatusCode != 400 || writeCalls != 0 {
		t.Fatalf("expected 400 without Jira write when required priority missing, got status %d writes %d", resp.StatusCode, writeCalls)
	}
}

func TestSprintBoardZeroOneTwoActiveSprintsAndProjectFilter(t *testing.T) {
	sprintsJSON := `{"isLast":true,"values":[]}`
	var lastIssueJQL string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			if r.URL.Query().Get("state") != "active" {
				http.Error(w, "expected state=active", 400)
				return
			}
			fmt.Fprint(w, sprintsJSON)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/configuration":
			fmt.Fprint(w, `{"estimation":{"type":"field","field":{"fieldId":"customfield_10020","displayName":"Story Points"}}}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint/51/issue":
			lastIssueJQL = r.URL.Query().Get("jql")
			fmt.Fprint(w, `{"total":2,"issues":[
				{"key":"ALP-1","fields":{"summary":"Build board","status":{"name":"In Progress"},"assignee":{"displayName":"Alice"},"project":{"id":"100"},"customfield_10020":3}},
				{"key":"OTH-9","fields":{"summary":"Other project card","status":{"name":"In Progress"},"assignee":{"displayName":"Bob"},"project":{"id":"200"},"customfield_10020":5}}
			]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint/52/issue":
			lastIssueJQL = r.URL.Query().Get("jql")
			fmt.Fprint(w, `{"total":1,"issues":[
				{"key":"ALP-2","fields":{"summary":"Second sprint card","status":{"name":"To Do"},"project":{"id":"100"},"customfield_10020":8}}
			]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)

	// 0 active sprints -> empty state
	body := readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(body, "目前沒有進行中的 Sprint") {
		t.Fatalf("expected empty active sprint state, got:\n%s", body)
	}

	// 1 active sprint -> auto-selected, shows sprint name, status column, card fields, Jira link, and filters out cross-project card
	sprintsJSON = `{"isLast":true,"values":[{"id":51,"name":"Sprint 51","state":"active"}]}`
	postForm(t, app, "/board/reload", nil, sess)
	body = readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(body, "Sprint 51") || !strings.Contains(body, "In Progress") || !strings.Contains(body, "ALP-1") || !strings.Contains(body, "Build board") || !strings.Contains(body, "Alice") || !strings.Contains(body, "3") || !strings.Contains(body, `href="https://alpha.atlassian.net/browse/ALP-1"`) {
		t.Fatalf("expected auto-selected Sprint 51 card with details, got:\n%s", body)
	}
	if !strings.Contains(body, `id="board-assignee-filter"`) || !strings.Contains(body, `value="Alice" data-board-assignee-option`) || !strings.Contains(body, `data-assignee="Alice"`) || !strings.Contains(body, `flex-wrap: nowrap; overflow-x: auto;`) {
		t.Fatalf("expected single-row board and multi-select assignee filter with Alice, got:\n%s", body)
	}
	if strings.Contains(body, "OTH-9") || strings.Contains(body, "Other project card") {
		t.Fatalf("cross-project issue must be filtered out, got:\n%s", body)
	}
	if !strings.Contains(lastIssueJQL, "project = 100") {
		t.Fatalf("expected project JQL filter on board sprint issues, got %q", lastIssueJQL)
	}

	// 2 active sprints -> requires manual selection, then shows chosen sprint's cards
	sprintsJSON = `{"isLast":true,"values":[{"id":51,"name":"Sprint 51","state":"active"},{"id":52,"name":"Sprint 52","state":"active"}]}`
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)
	body = readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(body, "請選擇目標 Sprint") || !strings.Contains(body, "Sprint 51") || !strings.Contains(body, "Sprint 52") || strings.Contains(body, "ALP-1") {
		t.Fatalf("expected manual sprint selector for 2 active sprints, got:\n%s", body)
	}

	resp := postForm(t, app, "/board/sprint", url.Values{"sprint_id": {"52"}}, sess)
	if resp.StatusCode/100 != 3 || resp.Header.Get("Location") != "/" {
		t.Fatalf("select sprint: status %d loc %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	body = readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(body, "Sprint 52") || !strings.Contains(body, "To Do") || !strings.Contains(body, "ALP-2") || !strings.Contains(body, "Second sprint card") || !strings.Contains(body, "8") {
		t.Fatalf("expected Sprint 52 cards after manual selection, got:\n%s", body)
	}
}

func TestSprintBoardCachesViewUntilManualReloadAndClearsOnScopeSwitch(t *testing.T) {
	board10FetchCount := 0
	board10CardSummary := "Initial card title"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"},{"id":"200","key":"BET","name":"Beta Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			if r.URL.Query().Get("projectKeyOrId") == "100" {
				fmt.Fprint(w, `{"values":[{"id":10,"name":"Board 10","type":"scrum"},{"id":11,"name":"Board 11","type":"scrum"}]}`)
				return
			}
			fmt.Fprint(w, `{"values":[{"id":20,"name":"Board 20","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[{"id":51,"name":"Sprint 10A","state":"active"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint/51/issue":
			board10FetchCount++
			fmt.Fprintf(w, `{"total":1,"issues":[{"key":"ALP-1","fields":{"summary":%q,"status":{"name":"To Do"},"project":{"id":"100"}}}]}`, board10CardSummary)
		case "/ex/jira/site-a/rest/agile/1.0/board/11/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[{"id":61,"name":"Sprint 11A","state":"active"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/11/sprint/61/issue":
			fmt.Fprint(w, `{"total":1,"issues":[{"key":"ALP-9","fields":{"summary":"Board 11 card","status":{"name":"Done"},"project":{"id":"100"}}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)

	// Initial load fetches once
	body := readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(body, "Initial card title") || board10FetchCount != 1 {
		t.Fatalf("expected initial card loaded once, count=%d:\n%s", board10FetchCount, body)
	}

	// Upstream changes, but revisiting / keeps cached board without re-fetching Jira
	board10CardSummary = "Updated card title"
	body = readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(body, "Initial card title") || strings.Contains(body, "Updated card title") || board10FetchCount != 1 {
		t.Fatalf("expected cached board on revisit without Jira fetch, count=%d:\n%s", board10FetchCount, body)
	}

	// Manual reload fetches latest data from Jira
	resp := postForm(t, app, "/board/reload", nil, sess)
	if resp.StatusCode/100 != 3 || resp.Header.Get("Location") != "/" {
		t.Fatalf("reload board: status %d loc %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	body = readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(body, "Updated card title") || board10FetchCount != 2 {
		t.Fatalf("expected updated card after manual reload, count=%d:\n%s", board10FetchCount, body)
	}

	// Switching board clears old cards and loads new board's sprint
	postForm(t, app, "/scope/board", url.Values{"board_id": {"11"}}, sess)
	body = readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(body, "Sprint 11A") || !strings.Contains(body, "Board 11 card") || strings.Contains(body, "Updated card title") {
		t.Fatalf("expected Board 11 sprint cards after switching board, got:\n%s", body)
	}

	// Switching to project without saved board hides old board cards
	postForm(t, app, "/scope/project", url.Values{"project_id": {"200"}}, sess)
	body = readBody(t, visit(t, app, "/", sess))
	if strings.Contains(body, "Board 11 card") || !strings.Contains(body, "尚未選擇 Board") {
		t.Fatalf("expected board cleared when switching to project without board, got:\n%s", body)
	}
}

func TestSprintBoardReloadFailurePreservesCachedViewAndSelectedSprint(t *testing.T) {
	failSprints := false
	failIssues := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Board 10","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			if failSprints {
				http.Error(w, "sprint api down", 503)
				return
			}
			fmt.Fprint(w, `{"isLast":true,"values":[{"id":51,"name":"Sprint 51","state":"active"},{"id":52,"name":"Sprint 52","state":"active"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint/52/issue":
			if failIssues {
				http.Error(w, "issue api down", 503)
				return
			}
			fmt.Fprint(w, `{"total":1,"issues":[{"key":"ALP-2","fields":{"summary":"Kept card","status":{"name":"To Do"},"project":{"id":"100"}}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)
	visit(t, app, "/", sess)
	postForm(t, app, "/board/sprint", url.Values{"sprint_id": {"52"}}, sess)

	// Reload failure on issues returns 502 and preserves Sprint 52 + Kept card
	failIssues = true
	resp := postForm(t, app, "/board/reload", nil, sess)
	body := readBody(t, resp)
	if resp.StatusCode != 502 || !strings.Contains(body, "無法取得看板卡片資料") || !strings.Contains(body, "Sprint 52") || !strings.Contains(body, "Kept card") {
		t.Fatalf("expected 502 preserving cached board on issue fetch failure, got %d:\n%s", resp.StatusCode, body)
	}

	// Reload failure on sprints returns 502 and preserves Sprint 52 + Kept card, and GET / still serves cached Sprint 52
	failIssues = false
	failSprints = true
	resp = postForm(t, app, "/board/reload", nil, sess)
	body = readBody(t, resp)
	if resp.StatusCode != 502 || !strings.Contains(body, "無法取得進行中的 Sprint 清單") || !strings.Contains(body, "Sprint 52") || !strings.Contains(body, "Kept card") {
		t.Fatalf("expected 502 preserving cached board on sprint fetch failure, got %d:\n%s", resp.StatusCode, body)
	}
	revisit := readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(revisit, "Sprint 52") || !strings.Contains(revisit, "Kept card") {
		t.Fatalf("expected revisit after failed reload to still show cached Sprint 52, got:\n%s", revisit)
	}
}

func TestSearchRequiresBoardAndScopesJQLAndFilterToProject(t *testing.T) {
	var seenJQLs []string
	var seenMaxResults []int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			// 0 active sprints — search must still be available once board is selected
			fmt.Fprint(w, `{"isLast":true,"values":[]}`)
		case "/ex/jira/site-a/rest/api/3/filter/my":
			fmt.Fprint(w, `[{"id":"77","name":"Unassigned Candidates","jql":"project in (ALP, OTH) AND (status = \"To Do\" OR assignee is EMPTY) ORDER BY priority DESC"}]`)
		case "/ex/jira/site-a/rest/api/3/filter/77":
			fmt.Fprint(w, `{"id":"77","name":"Unassigned Candidates","jql":"project in (ALP, OTH) AND (status = \"To Do\" OR assignee is EMPTY) ORDER BY priority DESC"}`)
		case "/ex/jira/site-a/rest/api/3/field":
			fmt.Fprint(w, `[{"id":"customfield_10025","name":"Sprint","schema":{"custom":"com.pyxis.greenhopper.jira:gh-sprint"}}]`)
		case "/ex/jira/site-a/rest/api/3/search/jql":
			var req struct {
				JQL        string `json:"jql"`
				MaxResults int    `json:"maxResults"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad json", 400)
				return
			}
			seenJQLs = append(seenJQLs, req.JQL)
			seenMaxResults = append(seenMaxResults, req.MaxResults)
			fmt.Fprint(w, `{"isLast":true,"issues":[
				{"key":"ALP-88","fields":{"summary":"Outside board filter issue","status":{"name":"Backlog"},"assignee":{"displayName":"Alice"},"project":{"id":"100"},"customfield_10025":[{"id":9,"name":"Sprint 9","state":"active"}]}},
				{"key":"OTH-1","fields":{"summary":"Cross project leak","status":{"name":"Backlog"},"project":{"id":"200"}}}
			]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)

	// Without a board selected, search UI is hidden and POST /search is rejected with 400
	noBoardPage := readBody(t, visit(t, app, "/", sess))
	if strings.Contains(noBoardPage, `action="/search"`) {
		t.Fatalf("search form should not be shown before selecting a board:\n%s", noBoardPage)
	}
	if resp := postForm(t, app, "/search", url.Values{"mode": {"jql"}, "jql": {"status = Open"}}, sess); resp.StatusCode != 400 {
		t.Fatalf("expected 400 when searching without board, got %d", resp.StatusCode)
	}
	if len(seenJQLs) != 0 {
		t.Fatalf("expected zero Jira searches before board selected, got %d", len(seenJQLs))
	}

	// Select board (with 0 active sprints) -> search UI appears with saved Filter option on /search
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)
	searchPage := readBody(t, visit(t, app, "/search", sess))
	if !strings.Contains(searchPage, `action="/search"`) || !strings.Contains(searchPage, "Unassigned Candidates") {
		t.Fatalf("expected search form and saved filter option, got:\n%s", searchPage)
	}

	// Search by JQL with OR + ORDER BY -> scoped cleanly, shows issue fields, filters out cross-project issue
	resp := postForm(t, app, "/search", url.Values{
		"mode": {"jql"},
		"jql":  {`status = "To Do" OR summary ~ "order by date" ORDER BY updated DESC`},
	}, sess)
	if resp.StatusCode/100 != 3 || resp.Header.Get("Location") != "/search" {
		t.Fatalf("jql search: status %d loc %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	body := readBody(t, visit(t, app, "/search", sess))
	if !strings.Contains(body, "ALP-88") || !strings.Contains(body, "Outside board filter issue") || !strings.Contains(body, "Backlog") || !strings.Contains(body, "Alice") || !strings.Contains(body, "Sprint 9") || !strings.Contains(body, `href="https://alpha.atlassian.net/browse/ALP-88"`) {
		t.Fatalf("expected search result row with key/summary/status/assignee/sprint/link, got:\n%s", body)
	}
	if strings.Contains(body, "OTH-1") || strings.Contains(body, "Cross project leak") {
		t.Fatalf("cross-project issue must not appear in search results:\n%s", body)
	}
	wantJQL1 := `project = 100 AND (status = "To Do" OR summary ~ "order by date") ORDER BY updated DESC`
	if len(seenJQLs) != 1 || seenJQLs[0] != wantJQL1 || seenMaxResults[0] != 50 {
		t.Fatalf("unexpected scoped JQL: got %q (maxResults=%v), want %q", seenJQLs, seenMaxResults, wantJQL1)
	}

	// Search by saved Filter -> loads live filter JQL and scopes it while keeping OR and ORDER BY
	resp = postForm(t, app, "/search", url.Values{
		"mode":      {"filter"},
		"filter_id": {"77"},
	}, sess)
	if resp.StatusCode/100 != 3 || resp.Header.Get("Location") != "/search" {
		t.Fatalf("filter search: status %d loc %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	wantJQL2 := `project = 100 AND (project in (ALP, OTH) AND (status = "To Do" OR assignee is EMPTY)) ORDER BY priority DESC`
	if len(seenJQLs) != 2 || seenJQLs[1] != wantJQL2 {
		t.Fatalf("unexpected filter scoped JQL: got %q, want %q", seenJQLs, wantJQL2)
	}
	afterFilter := readBody(t, visit(t, app, "/search", sess))
	if !strings.Contains(afterFilter, `<textarea id="search-jql-input"`) || !strings.Contains(afterFilter, `project in (ALP, OTH) AND (status = &#34;To Do&#34; OR assignee is EMPTY) ORDER BY priority DESC</textarea>`) {
		t.Fatalf("expected saved filter JQL populated in JQL textarea, got:\n%s", afterFilter)
	}
}

func TestSearchPaginationReloadAndErrorStates(t *testing.T) {
	makeIssues := func(start, count int) []map[string]any {
		out := make([]map[string]any, 0, count)
		for i := 0; i < count; i++ {
			n := start + i
			out = append(out, map[string]any{
				"key": fmt.Sprintf("ALP-%d", n),
				"fields": map[string]any{
					"summary": fmt.Sprintf("Candidate %d", n),
					"status":  map[string]any{"name": "To Do"},
					"project": map[string]any{"id": "100"},
				},
			})
		}
		return out
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[]}`)
		case "/ex/jira/site-a/rest/api/3/search/jql":
			var req struct {
				JQL           string `json:"jql"`
				MaxResults    int    `json:"maxResults"`
				NextPageToken string `json:"nextPageToken"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch {
			case strings.Contains(req.JQL, "invalid~syntax"):
				w.WriteHeader(400)
				fmt.Fprint(w, `{"errorMessages":["Error in the JQL Query"]}`)
			case strings.Contains(req.JQL, "upstream=down"):
				w.WriteHeader(503)
				fmt.Fprint(w, `{"errorMessages":["Service unavailable"]}`)
			case strings.Contains(req.JQL, "status = Empty"):
				fmt.Fprint(w, `{"isLast":true,"issues":[]}`)
			default:
				var resp map[string]any
				switch req.NextPageToken {
				case "":
					resp = map[string]any{"isLast": false, "nextPageToken": "page-2", "issues": makeIssues(1, 50)}
				case "page-2":
					resp = map[string]any{"isLast": false, "nextPageToken": "page-3", "issues": makeIssues(51, 50)}
				case "page-3":
					resp = map[string]any{"isLast": true, "issues": makeIssues(101, 5)}
				}
				_ = json.NewEncoder(w).Encode(resp)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)

	// Batch 1: 50 items with Load More
	postForm(t, app, "/search", url.Values{"mode": {"jql"}, "jql": {"assignee is EMPTY"}}, sess)
	body := readBody(t, visit(t, app, "/search", sess))
	if !strings.Contains(body, "已載入 50 筆") || !strings.Contains(body, "ALP-1") || !strings.Contains(body, "ALP-50") || strings.Contains(body, "ALP-51") || !strings.Contains(body, "載入更多") {
		t.Fatalf("expected first batch of 50 with load more, got:\n%s", body)
	}

	// Batch 2: appends 50 -> 100 items
	postForm(t, app, "/search/more", nil, sess)
	body = readBody(t, visit(t, app, "/search", sess))
	if !strings.Contains(body, "已載入 100 筆") || !strings.Contains(body, "ALP-1") || !strings.Contains(body, "ALP-100") || !strings.Contains(body, "載入更多") {
		t.Fatalf("expected 100 accumulated items with load more, got:\n%s", body)
	}

	// Batch 3: appends final 5 -> 105 items, no more button
	postForm(t, app, "/search/more", nil, sess)
	body = readBody(t, visit(t, app, "/search", sess))
	if !strings.Contains(body, "已載入 105 筆") || !strings.Contains(body, "ALP-105") || strings.Contains(body, `action="/search/more"`) {
		t.Fatalf("expected 105 items without load more button, got:\n%s", body)
	}

	// Reload restarts from batch 1 (50 items)
	postForm(t, app, "/search/reload", nil, sess)
	body = readBody(t, visit(t, app, "/search", sess))
	if !strings.Contains(body, "已載入 50 筆") || strings.Contains(body, "ALP-51") || !strings.Contains(body, "載入更多") {
		t.Fatalf("expected reload to reset to first 50 items, got:\n%s", body)
	}

	// Empty results vs invalid JQL (400) vs read failure (502)
	postForm(t, app, "/search", url.Values{"mode": {"jql"}, "jql": {"status = Empty"}}, sess)
	emptyBody := readBody(t, visit(t, app, "/search", sess))
	if !strings.Contains(emptyBody, "查無符合條件的票") {
		t.Fatalf("expected empty result message, got:\n%s", emptyBody)
	}

	invalidResp := postForm(t, app, "/search", url.Values{"mode": {"jql"}, "jql": {"invalid~syntax"}}, sess)
	invalidBody := readBody(t, invalidResp)
	if invalidResp.StatusCode != 400 || !strings.Contains(invalidBody, "查詢條件無效") || !strings.Contains(invalidBody, "Error in the JQL Query") {
		t.Fatalf("expected 400 invalid JQL message, got %d:\n%s", invalidResp.StatusCode, invalidBody)
	}

	failResp := postForm(t, app, "/search", url.Values{"mode": {"jql"}, "jql": {"upstream=down"}}, sess)
	failBody := readBody(t, failResp)
	if failResp.StatusCode != 502 || !strings.Contains(failBody, "無法讀取查詢結果") {
		t.Fatalf("expected 502 read failure message, got %d:\n%s", failResp.StatusCode, failBody)
	}
}

func TestSearchFilterPaginationPreservesJQLAndErrorClearsStaleResults(t *testing.T) {
	filterByIDCalls := 0
	filterJQL := `status = "To Do"`
	failMyFilters := true
	var seenSearchJQLs []string
	var sawIncludeFavs bool

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[]}`)
		case "/ex/jira/site-a/rest/api/3/filter/my":
			if r.URL.Query().Get("includeFavourites") == "true" {
				sawIncludeFavs = true
			}
			if failMyFilters {
				http.Error(w, "temporary filter outage", 503)
				return
			}
			fmt.Fprint(w, `[{"id":"77","name":"Team Filter","jql":"status = \"To Do\""}]`)
		case "/ex/jira/site-a/rest/api/3/filter/77":
			filterByIDCalls++
			fmt.Fprintf(w, `{"id":"77","name":"Team Filter","jql":%q}`, filterJQL)
		case "/ex/jira/site-a/rest/api/3/search/jql":
			var req struct {
				JQL           string `json:"jql"`
				NextPageToken string `json:"nextPageToken"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			seenSearchJQLs = append(seenSearchJQLs, req.JQL)
			if req.NextPageToken == "" {
				fmt.Fprint(w, `{"isLast":false,"nextPageToken":"tok-2","issues":[{"key":"ALP-1","fields":{"summary":"First row","status":{"name":"To Do"},"project":{"id":"100"}}}]}`)
				return
			}
			fmt.Fprint(w, `{"isLast":true,"issues":[{"key":"ALP-2","fields":{"summary":"Second row","status":{"name":"To Do"},"project":{"id":"100"}}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)

	// Transient myFilters failure shows error and retries on next visit instead of caching empty forever
	firstPage := readBody(t, visit(t, app, "/search", sess))
	if !strings.Contains(firstPage, "無法載入已存 Filter 清單") || !sawIncludeFavs {
		t.Fatalf("expected filter load error and includeFavourites=true, got:\n%s", firstPage)
	}
	failMyFilters = false
	retryPage := readBody(t, visit(t, app, "/search", sess))
	if !strings.Contains(retryPage, "Team Filter") {
		t.Fatalf("expected filter list to recover on revisit, got:\n%s", retryPage)
	}

	// Execute Filter -> then Jira changes Filter JQL -> Load More must keep original JQL without re-calling filterByID
	postForm(t, app, "/search", url.Values{"mode": {"filter"}, "filter_id": {"77"}}, sess)
	filterJQL = `status = "Done"`
	postForm(t, app, "/search/more", nil, sess)
	if filterByIDCalls != 1 {
		t.Fatalf("Load More should not re-fetch filter definition, filterByIDCalls=%d", filterByIDCalls)
	}
	if len(seenSearchJQLs) != 2 || seenSearchJQLs[0] != seenSearchJQLs[1] {
		t.Fatalf("Load More should continue with original JQL, got %q", seenSearchJQLs)
	}

	// Reload re-fetches updated Filter JQL
	postForm(t, app, "/search/reload", nil, sess)
	if filterByIDCalls != 2 || !strings.Contains(seenSearchJQLs[2], `status = "Done"`) {
		t.Fatalf("Reload should use updated filter JQL, calls=%d jqls=%q", filterByIDCalls, seenSearchJQLs)
	}

	// Failed Filter search clears stale rows and pagination
	resp := postForm(t, app, "/search", url.Values{"mode": {"filter"}, "filter_id": {""}}, sess)
	body := readBody(t, resp)
	if resp.StatusCode != 400 || strings.Contains(body, "ALP-1") || strings.Contains(body, "載入更多") {
		t.Fatalf("failed filter search should clear stale rows and pagination, got %d:\n%s", resp.StatusCode, body)
	}
}

func TestShortcutsPersistRenameEditAndExecuteLiveFilter(t *testing.T) {
	liveFilterJQL := `status = "To Do"`
	var seenJQLs []string
	var seenTokens []string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[]}`)
		case "/ex/jira/site-a/rest/api/3/filter/my":
			fmt.Fprint(w, `[{"id":"77","name":"Backlog Filter","jql":"status = \"To Do\""}]`)
		case "/ex/jira/site-a/rest/api/3/filter/77":
			fmt.Fprintf(w, `{"id":"77","name":"Backlog Filter","jql":%q}`, liveFilterJQL)
		case "/ex/jira/site-a/rest/api/3/search/jql":
			var req struct {
				JQL           string `json:"jql"`
				NextPageToken string `json:"nextPageToken"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			seenJQLs = append(seenJQLs, req.JQL)
			seenTokens = append(seenTokens, req.NextPageToken)
			if strings.Contains(req.JQL, `status = "In Review"`) {
				fmt.Fprint(w, `{"isLast":true,"issues":[{"key":"ALP-99","fields":{"summary":"Updated filter hit","status":{"name":"In Review"},"project":{"id":"100"}}}]}`)
				return
			}
			fmt.Fprint(w, `{"isLast":false,"nextPageToken":"p2","issues":[{"key":"ALP-1","fields":{"summary":"First hit","status":{"name":"To Do"},"project":{"id":"100"}}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	dataDir := t.TempDir()
	app := newScopeTestApp(upstream, dataDir)
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)

	// Create 2 JQL shortcuts and 1 Filter shortcut
	if resp := postForm(t, app, "/shortcuts", url.Values{"name": {"未指派"}, "type": {"jql"}, "jql": {"assignee is EMPTY"}}, sess); resp.StatusCode/100 != 3 {
		t.Fatalf("create jql shortcut 1: status %d", resp.StatusCode)
	}
	if resp := postForm(t, app, "/shortcuts", url.Values{"name": {"高優先"}, "type": {"jql"}, "jql": {"priority = High"}}, sess); resp.StatusCode/100 != 3 {
		t.Fatalf("create jql shortcut 2: status %d", resp.StatusCode)
	}
	if resp := postForm(t, app, "/shortcuts", url.Values{"name": {"常用 Filter"}, "type": {"filter"}, "filter_id": {"77"}}, sess); resp.StatusCode/100 != 3 {
		t.Fatalf("create filter shortcut: status %d", resp.StatusCode)
	}

	// Verify 3 UUID JSON files exist under hashed accountId / cloudId / projectId
	acctHash := sha256.Sum256([]byte("acct-1"))
	scDir := filepath.Join(dataDir, "accounts", hex.EncodeToString(acctHash[:]), "sites", "site-a", "projects", "100", "shortcuts")
	entries, err := os.ReadDir(scDir)
	if err != nil || len(entries) != 3 {
		t.Fatalf("expected 3 shortcut json files in %s, got %d err=%v", scDir, len(entries), err)
	}

	// Extract UUIDs from rendered search page form actions (public web seam)
	home := readBody(t, visit(t, app, "/search", sess))
	extractShortcutID := func(html, label string) string {
		re := regexp.MustCompile(`action="/shortcuts/([0-9a-f-]{36})/run"[^>]*>\s*<button[^>]*>` + regexp.QuoteMeta(label) + `</button>`)
		m := re.FindStringSubmatch(html)
		if len(m) != 2 {
			t.Fatalf("could not find shortcut %q in page:\n%s", label, html)
		}
		return m[1]
	}
	jql1ID := extractShortcutID(home, "未指派")
	jql2ID := extractShortcutID(home, "高優先")
	filterID := extractShortcutID(home, "常用 Filter")

	// Rename + edit JQL shortcut 1 -> preserves UUID (still 3 files), does not touch shortcut 2
	if resp := postForm(t, app, "/shortcuts/"+jql1ID+"/update", url.Values{"name": {"待認領"}, "jql": {"assignee is EMPTY AND status = Open"}}, sess); resp.StatusCode/100 != 3 {
		t.Fatalf("update shortcut: status %d", resp.StatusCode)
	}
	entries, err = os.ReadDir(scDir)
	if err != nil || len(entries) != 3 {
		t.Fatalf("rename should keep same UUID without creating a duplicate file, got %d files", len(entries))
	}

	// Restart app with same dataDir -> renamed shortcut and Filter shortcut still work
	restarted := newScopeTestApp(upstream, dataDir)
	sess2 := signIn(t, restarted, "granted")
	restartedHome := readBody(t, visit(t, restarted, "/search", sess2))
	if !strings.Contains(restartedHome, "待認領") || strings.Contains(restartedHome, ">未指派<") {
		t.Fatalf("expected renamed shortcut persisted after restart, got:\n%s", restartedHome)
	}

	// Run edited JQL shortcut 1 and untouched JQL shortcut 2
	postForm(t, restarted, "/shortcuts/"+jql1ID+"/run", nil, sess2)
	postForm(t, restarted, "/shortcuts/"+jql2ID+"/run", nil, sess2)
	if len(seenJQLs) != 2 || !strings.Contains(seenJQLs[0], "assignee is EMPTY AND status = Open") || !strings.Contains(seenJQLs[1], "priority = High") {
		t.Fatalf("editing shortcut 1 must only affect shortcut 1, got JQLs: %q", seenJQLs)
	}

	// Change Jira Filter definition -> running Filter shortcut fetches live definition from batch 1
	liveFilterJQL = `status = "In Review"`
	postForm(t, restarted, "/shortcuts/"+filterID+"/run", nil, sess2)
	body := readBody(t, visit(t, restarted, "/search", sess2))
	if !strings.Contains(body, "ALP-99") || !strings.Contains(body, "Updated filter hit") || seenTokens[2] != "" {
		t.Fatalf("expected live updated filter result from batch 1, tokens=%q body:\n%s", seenTokens, body)
	}
}

func TestShortcutsIsolateSameNameAcrossAccountSiteAndProject(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			var form map[string]string
			_ = json.NewDecoder(r.Body).Decode(&form)
			if form["code"] == "acct-2" {
				fmt.Fprint(w, `{"access_token":"tok-2","expires_in":3600}`)
				return
			}
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			if r.Header.Get("Authorization") == "Bearer tok-2" {
				fmt.Fprint(w, `{"account_id":"acct-2"}`)
				return
			}
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Site A","url":"https://a.atlassian.net","scopes":["read:jira-work","write:jira-work"]},{"id":"site-b","name":"Site B","url":"https://b.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"pa1","key":"PA1","name":"Project A1"},{"id":"pa2","key":"PA2","name":"Project A2"}]}`)
		case "/ex/jira/site-b/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"pb1","key":"PB1","name":"Project B1"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			if r.URL.Query().Get("projectKeyOrId") == "pa1" {
				fmt.Fprint(w, `{"values":[{"id":101,"name":"Board A1","type":"scrum"}]}`)
				return
			}
			fmt.Fprint(w, `{"values":[{"id":102,"name":"Board A2","type":"scrum"}]}`)
		case "/ex/jira/site-b/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":201,"name":"Board B1","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/101/sprint",
			"/ex/jira/site-a/rest/agile/1.0/board/102/sprint",
			"/ex/jira/site-b/rest/agile/1.0/board/201/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	dataDir := t.TempDir()
	app := newScopeTestApp(upstream, dataDir)
	sess1 := signIn(t, app, "acct-1")

	// Reject shortcut creation before selecting a board
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess1)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"pa1"}}, sess1)
	if resp := postForm(t, app, "/shortcuts", url.Values{"name": {"每日待辦"}, "type": {"jql"}, "jql": {"status = Open"}}, sess1); resp.StatusCode != 400 {
		t.Fatalf("expected 400 creating shortcut without board, got %d", resp.StatusCode)
	}

	// acct-1 / site-a / pa1 saves "每日待辦"
	postForm(t, app, "/scope/board", url.Values{"board_id": {"101"}}, sess1)
	postForm(t, app, "/shortcuts", url.Values{"name": {"每日待辦"}, "type": {"jql"}, "jql": {"labels = a1"}}, sess1)

	// acct-1 / site-a / pa2 saves same-name "每日待辦" with different JQL
	postForm(t, app, "/scope/project", url.Values{"project_id": {"pa2"}}, sess1)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"102"}}, sess1)
	postForm(t, app, "/shortcuts", url.Values{"name": {"每日待辦"}, "type": {"jql"}, "jql": {"labels = a2"}}, sess1)

	// acct-1 / site-b / pb1 saves same-name "每日待辦" with different JQL
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-b"}}, sess1)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"pb1"}}, sess1)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"201"}}, sess1)
	postForm(t, app, "/shortcuts", url.Values{"name": {"每日待辦"}, "type": {"jql"}, "jql": {"labels = b1"}}, sess1)

	// Switch back to site-a / pa1 -> only sees pa1's shortcut
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess1)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"pa1"}}, sess1)
	body := readBody(t, visit(t, app, "/search", sess1))
	if !strings.Contains(body, "labels = a1") || strings.Contains(body, "labels = a2") || strings.Contains(body, "labels = b1") {
		t.Fatalf("expected only pa1 shortcut when switching back, got:\n%s", body)
	}

	// acct-2 on same site-a / pa1 does not see acct-1's shortcut
	sess2 := signIn(t, app, "acct-2")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess2)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"pa1"}}, sess2)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"101"}}, sess2)
	body2 := readBody(t, visit(t, app, "/search", sess2))
	if strings.Contains(body2, "labels = a1") || !strings.Contains(body2, "目前沒有已保存的捷徑") {
		t.Fatalf("acct-2 must not see acct-1 shortcuts, got:\n%s", body2)
	}

	// Invalid shortcut ID returns 404
	if resp := postForm(t, app, "/shortcuts/not-a-uuid/run", nil, sess1); resp.StatusCode != 404 {
		t.Fatalf("expected 404 for invalid shortcut id, got %d", resp.StatusCode)
	}
}

func TestIssueDrawerOpens83rdItemAndClosesWithoutRequeryingList(t *testing.T) {
	searchCalls := 0
	makeIssues := func(start, count int) []map[string]any {
		out := make([]map[string]any, 0, count)
		for i := 0; i < count; i++ {
			n := start + i
			out = append(out, map[string]any{
				"key": fmt.Sprintf("ALP-%d", n),
				"fields": map[string]any{
					"summary": fmt.Sprintf("Candidate %d", n),
					"status":  map[string]any{"name": "To Do"},
					"project": map[string]any{"id": "100"},
				},
			})
		}
		return out
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/configuration":
			fmt.Fprint(w, `{"estimation":{"type":"field","field":{"fieldId":"customfield_10016","displayName":"Story Points"}}}`)
		case "/ex/jira/site-a/rest/api/3/field":
			fmt.Fprint(w, `[{"id":"customfield_10020","name":"Sprint","schema":{"custom":"com.pyxis.greenhopper.jira:gh-sprint"}}]`)
		case "/ex/jira/site-a/rest/api/3/search/jql":
			searchCalls++
			var req struct {
				NextPageToken string `json:"nextPageToken"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.NextPageToken == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{"isLast": false, "nextPageToken": "p2", "issues": makeIssues(1, 50)})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"isLast": true, "issues": makeIssues(51, 50)})
		case "/ex/jira/site-a/rest/api/3/issue/ALP-83":
			fmt.Fprint(w, `{
				"id":"8300",
				"key":"ALP-83",
				"fields":{
					"summary":"Candidate 83",
					"project":{"id":"100"},
					"status":{"name":"To Do"},
					"assignee":{"displayName":"Alice"},
					"priority":{"name":"High"},
					"customfield_10016":5,
					"customfield_10020":[{"id":9,"name":"Sprint 9","state":"active"}],
					"description":{
						"type":"doc","version":1,
						"content":[
							{"type":"paragraph","content":[{"type":"text","text":"Detailed spec for 83","marks":[{"type":"strong"}]}]},
							{"type":"bulletList","content":[{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"Check edge case"}]}]}]}
						]
					}
				}
			}`)
		case "/ex/jira/site-a/rest/api/3/issue/ALP-84":
			fmt.Fprint(w, `{
				"id":"8400",
				"key":"ALP-84",
				"fields":{
					"summary":"Candidate 84",
					"project":{"id":"100"},
					"status":{"name":"In Progress"},
					"description":{"type":"doc","version":1,"content":[{"type":"paragraph","content":[{"type":"text","text":"Plain description 84"}]}]}
				}
			}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)

	// Load 2 batches = 100 issues
	postForm(t, app, "/search", url.Values{"mode": {"jql"}, "jql": {"assignee is EMPTY"}}, sess)
	postForm(t, app, "/search/more", nil, sess)
	if searchCalls != 2 {
		t.Fatalf("expected 2 search calls for 2 batches, got %d", searchCalls)
	}

	// Open 83rd issue via drawer fragment header (in-place update preserving scroll position)
	req := httptest.NewRequest("GET", "/issues/ALP-83", nil)
	req.Header.Set("X-Mini-Jira-Drawer", "1")
	req.AddCookie(sess)
	drawerResp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { drawerResp.Body.Close() })
	drawerBody := readBody(t, drawerResp)
	if drawerResp.StatusCode != 200 || !strings.Contains(drawerBody, "ALP-83") || !strings.Contains(drawerBody, "Detailed spec for 83") || !strings.Contains(drawerBody, "Check edge case") || !strings.Contains(drawerBody, "Alice") || !strings.Contains(drawerBody, "High") || !strings.Contains(drawerBody, "5") || !strings.Contains(drawerBody, "Sprint 9") || !strings.Contains(drawerBody, "富文字") || !strings.Contains(drawerBody, `href="https://alpha.atlassian.net/browse/ALP-83"`) {
		t.Fatalf("expected drawer fragment for ALP-83 with rich-format notice and Jira link, got %d:\n%s", drawerResp.StatusCode, drawerBody)
	}

	// Switch to 84th issue via full GET /issues/ALP-84 -> shows ALP-84 drawer while keeping all 100 rows
	body84 := readBody(t, visit(t, app, "/issues/ALP-84", sess))
	if !strings.Contains(body84, "Plain description 84") || !strings.Contains(body84, "已載入 100 筆") {
		t.Fatalf("expected ALP-84 drawer alongside 100 search rows, got:\n%s", body84)
	}

	// Close drawer -> 100 rows keep original order and NO re-query was sent to Jira
	closeResp := postForm(t, app, "/drawer/close", url.Values{"return_to": {"search"}}, sess)
	if closeResp.StatusCode/100 != 3 || closeResp.Header.Get("Location") != "/search" {
		t.Fatalf("close drawer: status %d loc %q", closeResp.StatusCode, closeResp.Header.Get("Location"))
	}
	afterClose := readBody(t, visit(t, app, "/search", sess))
	if strings.Contains(afterClose, "Plain description 84") || !strings.Contains(afterClose, "已載入 100 筆") {
		t.Fatalf("expected drawer closed with 100 rows intact, got:\n%s", afterClose)
	}
	i1 := strings.Index(afterClose, "ALP-1")
	i50 := strings.Index(afterClose, "ALP-50")
	i83 := strings.Index(afterClose, "ALP-83")
	i100 := strings.Index(afterClose, "ALP-100")
	if !(i1 >= 0 && i1 < i50 && i50 < i83 && i83 < i100) {
		t.Fatalf("expected original 100-row order preserved, indices: %d %d %d %d", i1, i50, i83, i100)
	}
	if searchCalls != 2 {
		t.Fatalf("opening/switching/closing drawer must not re-query Jira search, searchCalls=%d", searchCalls)
	}
}

func TestIssueDrawerBlocksCrossProjectAndHandlesErrors(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[]}`)
		case "/ex/jira/site-a/rest/api/3/issue/OTH-9":
			fmt.Fprint(w, `{"key":"OTH-9","fields":{"summary":"Secret other project","project":{"id":"200"},"description":{"type":"doc","version":1,"content":[{"type":"paragraph","content":[{"type":"text","text":"Confidential"}]}]}}}`)
		case "/ex/jira/site-a/rest/api/3/issue/ALP-NOPROJ":
			fmt.Fprint(w, `{"key":"ALP-NOPROJ","fields":{"summary":"Missing project id"}}`)
		case "/ex/jira/site-a/rest/api/3/issue/ALP-1":
			fmt.Fprint(w, `{"key":"ALP-1","fields":{"summary":"Valid issue 1","project":{"id":"100"}}}`)
		case "/ex/jira/site-a/rest/api/3/issue/ALP-404":
			http.Error(w, `{"errorMessages":["Issue does not exist"]}`, 404)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)

	// Open a valid issue first, then fail on switching to another -> stale issue must not resurrect on GET /
	visit(t, app, "/issues/ALP-1", sess)

	// Cross-project issue and missing project.id both fail closed with 403 and never leak content
	for _, key := range []string{"OTH-9", "ALP-NOPROJ"} {
		req := httptest.NewRequest("GET", "/issues/"+key, nil)
		req.Header.Set("X-Mini-Jira-Drawer", "1")
		req.AddCookie(sess)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		body := readBody(t, resp)
		resp.Body.Close()
		if resp.StatusCode != 403 || !strings.Contains(body, "不屬於目前選定的專案") || strings.Contains(body, "Secret other project") || strings.Contains(body, "Missing project id") {
			t.Fatalf("expected 403 blocking %s, got %d:\n%s", key, resp.StatusCode, body)
		}
	}

	// Revisiting / after failed switch must NOT resurrect ALP-1 in the drawer
	homeAfterFail := readBody(t, visit(t, app, "/", sess))
	if strings.Contains(homeAfterFail, "Valid issue 1") {
		t.Fatalf("stale drawer issue should be cleared after failed switch:\n%s", homeAfterFail)
	}

	// Missing issue returns 404 with clean error notice
	resp404 := visit(t, app, "/issues/ALP-404", sess)
	body404 := readBody(t, resp404)
	if resp404.StatusCode != 404 || !strings.Contains(body404, "無法讀取票券內容") {
		t.Fatalf("expected 404 for missing issue, got %d:\n%s", resp404.StatusCode, body404)
	}

	// Unauthenticated drawer fragment request returns 401 instead of redirecting to full home HTML
	unauthReq := httptest.NewRequest("GET", "/issues/ALP-1", nil)
	unauthReq.Header.Set("X-Mini-Jira-Drawer", "1")
	unauthResp, err := app.Test(unauthReq)
	if err != nil {
		t.Fatal(err)
	}
	defer unauthResp.Body.Close()
	unauthBody := readBody(t, unauthResp)
	if unauthResp.StatusCode != 401 || !strings.Contains(unauthBody, "登入已過期") {
		t.Fatalf("expected 401 drawer error for expired session, got %d:\n%s", unauthResp.StatusCode, unauthBody)
	}
}

func TestEditIssueUpdatesRowInPlacePreservesRichTextAndHandlesRejection(t *testing.T) {
	searchCalls := 0
	alp83Assigned := false
	rejectPut := false
	var putPayloads []map[string]any

	makeIssues := func(start, count int) []map[string]any {
		out := make([]map[string]any, 0, count)
		for i := 0; i < count; i++ {
			n := start + i
			if n == 83 && alp83Assigned {
				continue
			}
			out = append(out, map[string]any{
				"key": fmt.Sprintf("ALP-%d", n),
				"fields": map[string]any{
					"summary": fmt.Sprintf("Candidate %d", n),
					"status":  map[string]any{"name": "To Do"},
					"project": map[string]any{"id": "100"},
				},
			})
		}
		return out
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/configuration":
			fmt.Fprint(w, `{"estimation":{"type":"field","field":{"fieldId":"customfield_10016","displayName":"Story Points"}}}`)
		case "/ex/jira/site-a/rest/api/3/user/assignable/search":
			fmt.Fprint(w, `[{"accountId":"u-1","displayName":"Alice"}]`)
		case "/ex/jira/site-a/rest/api/3/search/jql":
			searchCalls++
			var req struct {
				NextPageToken string `json:"nextPageToken"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.NextPageToken == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{"isLast": false, "nextPageToken": "p2", "issues": makeIssues(1, 50)})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"isLast": true, "issues": makeIssues(51, 50)})
		case "/ex/jira/site-a/rest/api/3/issue/ALP-83/editmeta":
			fmt.Fprint(w, `{"fields":{
				"summary":{"name":"Summary","schema":{"type":"string","system":"summary"}},
				"description":{"name":"Description","schema":{"type":"doc","system":"description"}},
				"assignee":{"name":"Assignee","schema":{"type":"user","system":"assignee"}},
				"priority":{"name":"Priority","schema":{"type":"priority","system":"priority"},"allowedValues":[{"id":"2","name":"High"},{"id":"3","name":"Medium"}]},
				"customfield_10016":{"name":"Story Points","schema":{"type":"number"}}
			}}`)
		case "/ex/jira/site-a/rest/api/3/issue/ALP-83":
			if r.Method == "PUT" {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				putPayloads = append(putPayloads, body)
				if rejectPut {
					w.WriteHeader(403)
					fmt.Fprint(w, `{"errorMessages":["Permission denied"]}`)
					return
				}
				if f, ok := body["fields"].(map[string]any); ok {
					if _, hasAsg := f["assignee"]; hasAsg {
						alp83Assigned = true
					}
				}
				w.WriteHeader(204)
				return
			}
			fmt.Fprint(w, `{
				"key":"ALP-83",
				"fields":{
					"summary":"Candidate 83",
					"project":{"id":"100"},
					"status":{"name":"To Do"},
					"priority":{"id":"3","name":"Medium"},
					"customfield_10016":5,
					"description":{"type":"doc","version":1,"content":[{"type":"paragraph","content":[{"type":"text","text":"Rich spec","marks":[{"type":"strong"}]}]}]}
				}
			}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)

	// Load 2 batches = 100 unassigned issues, open #83
	postForm(t, app, "/search", url.Values{"mode": {"jql"}, "jql": {"assignee is EMPTY"}}, sess)
	postForm(t, app, "/search/more", nil, sess)
	visit(t, app, "/issues/ALP-83", sess)

	// 1. Assign #83 to Alice -> only assignee sent in PUT, row #83 shows Alice in place, no re-query
	resp := postForm(t, app, "/issues/ALP-83/edit", url.Values{
		"site_id":      {"site-a"},
		"project_id":   {"100"},
		"summary":      {"Candidate 83"},
		"assignee":     {"u-1"},
		"priority":     {"3"},
		"story_points": {"5"},
	}, sess)
	body := readBody(t, resp)
	if resp.StatusCode != 200 || !strings.Contains(body, "已儲存") || !strings.Contains(body, "Alice") || !strings.Contains(body, "已載入 100 筆") {
		t.Fatalf("expected saved edit with updated row in 100-row list, got %d:\n%s", resp.StatusCode, body)
	}
	if len(putPayloads) != 1 {
		t.Fatalf("expected 1 PUT, got %d", len(putPayloads))
	}
	f0, _ := putPayloads[0]["fields"].(map[string]any)
	if len(f0) != 1 || f0["assignee"] == nil {
		t.Fatalf("expected diff-only PUT with only assignee, got: %#v", f0)
	}
	if searchCalls != 2 {
		t.Fatalf("edit must not re-query search list, searchCalls=%d", searchCalls)
	}

	// 2. Edit ONLY title -> PUT contains only summary, preserving rich-text description
	resp = postForm(t, app, "/issues/ALP-83/edit", url.Values{
		"site_id":      {"site-a"},
		"project_id":   {"100"},
		"summary":      {"Renamed 83"},
		"assignee":     {"u-1"},
		"priority":     {"3"},
		"story_points": {"5"},
	}, sess)
	if resp.StatusCode != 200 || len(putPayloads) != 2 {
		t.Fatalf("expected 2nd PUT for title-only edit, status=%d puts=%d", resp.StatusCode, len(putPayloads))
	}
	f1, _ := putPayloads[1]["fields"].(map[string]any)
	if len(f1) != 1 || f1["summary"] != "Renamed 83" {
		t.Fatalf("expected title-only PUT without description, got: %#v", f1)
	}

	// 3. Jira rejects write (403) -> does not mark as saved, keeps draft, does not mutate list row
	rejectPut = true
	resp = postForm(t, app, "/issues/ALP-83/edit", url.Values{
		"site_id":      {"site-a"},
		"project_id":   {"100"},
		"summary":      {"Rejected Title"},
		"assignee":     {"u-1"},
		"priority":     {"3"},
		"story_points": {"5"},
	}, sess)
	rejBody := readBody(t, resp)
	if resp.StatusCode != 403 || !strings.Contains(rejBody, "Permission denied") || !strings.Contains(rejBody, "Rejected Title") || strings.Contains(rejBody, "已儲存") {
		t.Fatalf("expected 403 keeping draft without saved banner, got %d:\n%s", resp.StatusCode, rejBody)
	}

	// 4. Close drawer -> 100 rows preserved with ALP-83 still present; Reload search -> ALP-83 exits unassigned results
	postForm(t, app, "/drawer/close", url.Values{"return_to": {"search"}}, sess)
	afterClose := readBody(t, visit(t, app, "/search", sess))
	if !strings.Contains(afterClose, "已載入 100 筆") || !strings.Contains(afterClose, "Renamed 83") || !strings.Contains(afterClose, "Alice") || strings.Contains(afterClose, "Rejected Title") {
		t.Fatalf("expected 100 rows preserved with saved values (not rejected draft), got:\n%s", afterClose)
	}
	postForm(t, app, "/search/reload", nil, sess)
	postForm(t, app, "/search/more", nil, sess)
	afterReload := readBody(t, visit(t, app, "/search", sess))
	if strings.Contains(afterReload, "ALP-83") {
		t.Fatalf("assigned ALP-83 should exit unassigned list after reload:\n%s", afterReload)
	}
}

func TestUnsavedDrawerDraftGuardsAllThreeScopeSwitchesAndBlocksOutOfScopeEdit(t *testing.T) {
	putCalls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Site A","url":"https://a.atlassian.net","scopes":["read:jira-work","write:jira-work"]},{"id":"site-b","name":"Site B","url":"https://b.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"pa1","key":"PA1","name":"Project A1"},{"id":"pa2","key":"PA2","name":"Project A2"}]}`)
		case "/ex/jira/site-b/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"pb1","key":"PB1","name":"Project B1"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			if r.URL.Query().Get("projectKeyOrId") == "pa1" {
				fmt.Fprint(w, `{"values":[{"id":10,"name":"Board 10","type":"scrum"},{"id":11,"name":"Board 11","type":"scrum"}]}`)
				return
			}
			fmt.Fprint(w, `{"values":[{"id":12,"name":"Board 12","type":"scrum"}]}`)
		case "/ex/jira/site-b/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":20,"name":"Board 20","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint",
			"/ex/jira/site-a/rest/agile/1.0/board/11/sprint",
			"/ex/jira/site-a/rest/agile/1.0/board/12/sprint",
			"/ex/jira/site-b/rest/agile/1.0/board/20/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[]}`)
		case "/ex/jira/site-a/rest/api/3/issue/PA1-1/editmeta":
			fmt.Fprint(w, `{"fields":{"summary":{"name":"Summary","schema":{"type":"string","system":"summary"}}}}`)
		case "/ex/jira/site-a/rest/api/3/issue/PA1-1":
			if r.Method == "PUT" {
				putCalls++
				w.WriteHeader(204)
				return
			}
			fmt.Fprint(w, `{"key":"PA1-1","fields":{"summary":"Original Title","project":{"id":"pa1"},"status":{"name":"To Do"}}}`)
		case "/ex/jira/site-a/rest/api/3/issue/PA2-9":
			if r.Method == "PUT" {
				putCalls++
				w.WriteHeader(204)
				return
			}
			fmt.Fprint(w, `{"key":"PA2-9","fields":{"summary":"Other Project","project":{"id":"pa2"}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"pa1"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)

	// Out-of-scope edits must never send PUT to Jira
	if resp := postForm(t, app, "/issues/PA1-1/edit", url.Values{"site_id": {"site-b"}, "project_id": {"pa1"}, "summary": {"Bad"}}, sess); resp.StatusCode != 400 {
		t.Fatalf("expected 400 for wrong site_id, got %d", resp.StatusCode)
	}
	if resp := postForm(t, app, "/issues/PA1-1/edit", url.Values{"site_id": {"site-a"}, "project_id": {"pa2"}, "summary": {"Bad"}}, sess); resp.StatusCode != 400 {
		t.Fatalf("expected 400 for wrong project_id, got %d", resp.StatusCode)
	}
	if resp := postForm(t, app, "/issues/PA2-9/edit", url.Values{"site_id": {"site-a"}, "project_id": {"pa1"}, "summary": {"Bad"}}, sess); resp.StatusCode != 403 {
		t.Fatalf("expected 403 for cross-project issue edit, got %d", resp.StatusCode)
	}
	if putCalls != 0 {
		t.Fatalf("expected zero PUT calls for out-of-scope edits, got %d", putCalls)
	}

	// Open PA1-1 and make an unsaved draft via each of the 3 switch levels: Board, Project, Site
	for _, tc := range []struct {
		name      string
		path      string
		field     string
		target    string
		stayName  string
		movedName string
	}{
		{"board", "/scope/board", "board_id", "11", "Board 10", "Board 11"},
		{"project", "/scope/project", "project_id", "pa2", "Project A1", "Project A2"},
		{"site", "/scope/site", "site_id", "site-b", "Site A", "Site B"},
	} {
		// Reset to Site A / PA1 / Board 10 and open PA1-1
		postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}, "discard_draft": {"1"}}, sess)
		postForm(t, app, "/scope/project", url.Values{"project_id": {"pa1"}, "discard_draft": {"1"}}, sess)
		postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}, "discard_draft": {"1"}}, sess)
		visit(t, app, "/issues/PA1-1", sess)

		// Attempt switch with dirty=1 -> intercepted (409) with keep-editing and discard-and-switch options
		resp := postForm(t, app, tc.path, url.Values{
			tc.field:        {tc.target},
			"dirty":         {"1"},
			"draft_summary": {"Unsaved " + tc.name},
		}, sess)
		body := readBody(t, resp)
		if resp.StatusCode != 409 || !strings.Contains(body, "繼續編輯") || !strings.Contains(body, "捨棄修改並切換") || !strings.Contains(body, "Unsaved "+tc.name) {
			t.Fatalf("%s: expected 409 unsaved confirmation keeping draft, got %d:\n%s", tc.name, resp.StatusCode, body)
		}

		// Choose "繼續編輯" -> stays on original scope with draft preserved
		postForm(t, app, "/scope/cancel-switch", nil, sess)
		stayed := readBody(t, visit(t, app, "/", sess))
		if !strings.Contains(stayed, tc.stayName) || !strings.Contains(stayed, "Unsaved "+tc.name) {
			t.Fatalf("%s: continue editing should keep %s and draft, got:\n%s", tc.name, tc.stayName, stayed)
		}

		// Choose "捨棄修改並切換" -> switches to target and closes drawer
		discard := postForm(t, app, tc.path, url.Values{
			tc.field:        {tc.target},
			"discard_draft": {"1"},
		}, sess)
		if discard.StatusCode/100 != 3 || discard.Header.Get("Location") != "/" {
			t.Fatalf("%s: discard and switch expected redirect, got %d %q", tc.name, discard.StatusCode, discard.Header.Get("Location"))
		}
		moved := readBody(t, visit(t, app, "/", sess))
		if !strings.Contains(moved, tc.movedName) || strings.Contains(moved, "Unsaved "+tc.name) {
			t.Fatalf("%s: discard and switch should move to %s and close drawer, got:\n%s", tc.name, tc.movedName, moved)
		}
	}
}

func TestEditIssueNormalizesCRLFPreservesUnknownAssigneeAndClearedDraft(t *testing.T) {
	var lastPut map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Site A","url":"https://a.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"pa1","key":"PA1","name":"Project A1"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Board 10","type":"scrum"},{"id":11,"name":"Board 11","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint", "/ex/jira/site-a/rest/agile/1.0/board/11/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[]}`)
		case "/ex/jira/site-a/rest/api/3/user/assignable/search":
			// Current assignee u-old is NOT in assignable list
			fmt.Fprint(w, `[{"accountId":"u-1","displayName":"Alice"}]`)
		case "/ex/jira/site-a/rest/api/3/issue/PA1-1/editmeta":
			fmt.Fprint(w, `{"fields":{
				"summary":{"name":"Summary","schema":{"type":"string","system":"summary"}},
				"description":{"name":"Description","schema":{"type":"doc","system":"description"}},
				"assignee":{"name":"Assignee","schema":{"type":"user","system":"assignee"}},
				"customfield_10016":{"name":"Story Points","schema":{"type":"number"}}
			}}`)
		case "/ex/jira/site-a/rest/api/3/issue/PA1-1":
			if r.Method == "PUT" {
				_ = json.NewDecoder(r.Body).Decode(&lastPut)
				w.WriteHeader(204)
				return
			}
			fmt.Fprint(w, `{
				"key":"PA1-1",
				"fields":{
					"summary":"Old Title",
					"project":{"id":"pa1"},
					"status":{"name":"To Do"},
					"assignee":{"accountId":"u-old","displayName":"Former Dev"},
					"customfield_10016":5,
					"description":{"type":"doc","version":1,"content":[
						{"type":"paragraph","content":[{"type":"text","text":"Line 1"}]},
						{"type":"paragraph","content":[{"type":"text","text":"Line 2"}]}
					]}
				}
			}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"pa1"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)

	// Opening PA1-1 includes current assignee u-old in dropdown options even if absent from assignableUsers
	drawerPage := readBody(t, visit(t, app, "/issues/PA1-1", sess))
	if !strings.Contains(drawerPage, `value="u-old" selected`) {
		t.Fatalf("expected current assignee u-old preserved in select options:\n%s", drawerPage)
	}

	// Submitting CRLF description while only changing summary must NOT send description in PUT
	resp := postForm(t, app, "/issues/PA1-1/edit", url.Values{
		"site_id":      {"site-a"},
		"project_id":   {"pa1"},
		"summary":      {"New Title"},
		"description":  {"Line 1\r\nLine 2"},
		"assignee":     {"u-old"},
		"story_points": {"5"},
	}, sess)
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 edit, got %d", resp.StatusCode)
	}
	f, _ := lastPut["fields"].(map[string]any)
	if len(f) != 1 || f["summary"] != "New Title" {
		t.Fatalf("expected only summary in PUT (no CRLF description or assignee), got: %#v", f)
	}

	// Clearing story_points in unsaved draft is preserved across "繼續編輯"
	postForm(t, app, "/scope/board", url.Values{
		"board_id":           {"11"},
		"dirty":              {"1"},
		"draft_story_points": {""},
	}, sess)
	postForm(t, app, "/scope/cancel-switch", nil, sess)
	stayed := readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(stayed, `name="story_points" value=""`) {
		t.Fatalf("expected cleared draft_story_points preserved on continue editing:\n%s", stayed)
	}
}

func TestTransitionIssueDirectlyAndAfterEditPreservesList(t *testing.T) {
	searchCalls := 0
	currentStatus := "To Do"
	var postedTransitions []string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[]}`)
		case "/ex/jira/site-a/rest/api/3/search/jql":
			searchCalls++
			fmt.Fprint(w, `{"isLast":true,"issues":[
				{"key":"ALP-1","fields":{"summary":"Candidate 1","status":{"name":"To Do"},"project":{"id":"100"}}},
				{"key":"ALP-2","fields":{"summary":"Candidate 2","status":{"name":"To Do"},"project":{"id":"100"}}}
			]}`)
		case "/ex/jira/site-a/rest/api/3/issue/ALP-1/editmeta":
			fmt.Fprint(w, `{"fields":{"summary":{"name":"Summary","schema":{"type":"string","system":"summary"}}}}`)
		case "/ex/jira/site-a/rest/api/3/issue/ALP-1":
			if r.Method == "PUT" {
				w.WriteHeader(204)
				return
			}
			fmt.Fprintf(w, `{"key":"ALP-1","fields":{"summary":"Candidate 1","project":{"id":"100"},"status":{"name":%q}}}`, currentStatus)
		case "/ex/jira/site-a/rest/api/3/issue/ALP-1/transitions":
			if r.Method == "POST" {
				var body struct {
					Transition struct {
						ID string `json:"id"`
					} `json:"transition"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				postedTransitions = append(postedTransitions, body.Transition.ID)
				if body.Transition.ID == "21" {
					currentStatus = "In Progress"
				} else if body.Transition.ID == "31" {
					currentStatus = "Done"
				}
				w.WriteHeader(204)
				return
			}
			if currentStatus == "To Do" {
				fmt.Fprint(w, `{"transitions":[
					{"id":"21","name":"Start Progress","hasScreen":false,"to":{"name":"In Progress"},"fields":{}},
					{"id":"41","name":"Resolve","hasScreen":true,"to":{"name":"Resolved"},"fields":{"resolution":{"required":true,"hasDefaultValue":false,"name":"Resolution"}}}
				]}`)
				return
			}
			fmt.Fprint(w, `{"transitions":[{"id":"31","name":"Complete","hasScreen":false,"to":{"name":"Done"},"fields":{}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)
	postForm(t, app, "/search", url.Values{"mode": {"jql"}, "jql": {"status = \"To Do\""}}, sess)

	// Open ALP-1 -> shows Start Progress button and Resolve Jira-only notice
	drawerPage := readBody(t, visit(t, app, "/issues/ALP-1", sess))
	if !strings.Contains(drawerPage, "Start Progress") || !strings.Contains(drawerPage, "Resolve") || !strings.Contains(drawerPage, "Resolution") {
		t.Fatalf("expected available transitions and required-field notice, got:\n%s", drawerPage)
	}

	// Direct transition without any field draft -> updates sidebar + row status, reloads next transitions, no re-query
	resp := postForm(t, app, "/issues/ALP-1/transition", url.Values{
		"site_id":       {"site-a"},
		"project_id":    {"100"},
		"transition_id": {"21"},
	}, sess)
	body := readBody(t, resp)
	if resp.StatusCode != 200 || !strings.Contains(body, "已轉換狀態") || !strings.Contains(body, "In Progress") || !strings.Contains(body, "Complete") || !strings.Contains(body, "ALP-2") {
		t.Fatalf("expected direct transition success with updated row and next transitions, got %d:\n%s", resp.StatusCode, body)
	}
	if searchCalls != 1 {
		t.Fatalf("transition must not re-query search list, searchCalls=%d", searchCalls)
	}

	// Save field edit then transition to Done -> both title and Done status reflected
	postForm(t, app, "/issues/ALP-1/edit", url.Values{
		"site_id":    {"site-a"},
		"project_id": {"100"},
		"summary":    {"Updated Candidate 1"},
	}, sess)
	resp2 := postForm(t, app, "/issues/ALP-1/transition", url.Values{
		"site_id":       {"site-a"},
		"project_id":    {"100"},
		"transition_id": {"31"},
	}, sess)
	body2 := readBody(t, resp2)
	if resp2.StatusCode != 200 || !strings.Contains(body2, "Updated Candidate 1") || !strings.Contains(body2, "Done") || len(postedTransitions) != 2 {
		t.Fatalf("expected edit-then-transition success, got %d transitions=%v:\n%s", resp2.StatusCode, postedTransitions, body2)
	}
}

func TestTransitionBlocksScreenRequiredRejectionAndCrossScope(t *testing.T) {
	transitionWrites := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]},{"id":"site-b","name":"Beta Site","url":"https://beta.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[]}`)
		case "/ex/jira/site-a/rest/api/3/search/jql":
			fmt.Fprint(w, `{"isLast":true,"issues":[{"key":"ALP-1","fields":{"summary":"Candidate 1","status":{"name":"To Do"},"project":{"id":"100"}}}]}`)
		case "/ex/jira/site-a/rest/api/3/issue/ALP-1":
			fmt.Fprint(w, `{"key":"ALP-1","fields":{"summary":"Candidate 1","project":{"id":"100"},"status":{"name":"To Do"}}}`)
		case "/ex/jira/site-a/rest/api/3/issue/OTH-9":
			fmt.Fprint(w, `{"key":"OTH-9","fields":{"summary":"Other Project","project":{"id":"200"},"status":{"name":"To Do"}}}`)
		case "/ex/jira/site-a/rest/api/3/issue/ALP-1/transitions":
			if r.Method == "POST" {
				transitionWrites++
				w.WriteHeader(403)
				fmt.Fprint(w, `{"errorMessages":["Workflow condition failed"]}`)
				return
			}
			fmt.Fprint(w, `{"transitions":[
				{"id":"21","name":"Start Progress","hasScreen":false,"to":{"name":"In Progress"},"fields":{}},
				{"id":"41","name":"Resolve","hasScreen":true,"to":{"name":"Resolved"},"fields":{"resolution":{"required":true,"hasDefaultValue":false,"name":"Resolution"}}}
			]}`)
		case "/ex/jira/site-a/rest/api/3/issue/OTH-9/transitions", "/ex/jira/site-b/rest/api/3/issue/ALP-1/transitions":
			if r.Method == "POST" {
				transitionWrites++
			}
			w.WriteHeader(204)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)
	postForm(t, app, "/search", url.Values{"mode": {"jql"}, "jql": {"status = \"To Do\""}}, sess)
	visit(t, app, "/issues/ALP-1", sess)

	// Cross-site, cross-project, and cross-project-issue transitions must never write to Jira
	if resp := postForm(t, app, "/issues/ALP-1/transition", url.Values{"site_id": {"site-b"}, "project_id": {"100"}, "transition_id": {"21"}}, sess); resp.StatusCode != 400 {
		t.Fatalf("expected 400 for cross-site transition, got %d", resp.StatusCode)
	}
	if resp := postForm(t, app, "/issues/ALP-1/transition", url.Values{"site_id": {"site-a"}, "project_id": {"200"}, "transition_id": {"21"}}, sess); resp.StatusCode != 400 {
		t.Fatalf("expected 400 for cross-project transition, got %d", resp.StatusCode)
	}
	if resp := postForm(t, app, "/issues/OTH-9/transition", url.Values{"site_id": {"site-a"}, "project_id": {"100"}, "transition_id": {"21"}}, sess); resp.StatusCode != 403 {
		t.Fatalf("expected 403 for cross-project issue transition, got %d", resp.StatusCode)
	}

	// Screen-required transition is rejected with 400 without writing to Jira or showing success
	screenResp := postForm(t, app, "/issues/ALP-1/transition", url.Values{"site_id": {"site-a"}, "project_id": {"100"}, "transition_id": {"41"}}, sess)
	screenBody := readBody(t, screenResp)
	if screenResp.StatusCode != 400 || !strings.Contains(screenBody, "補填特殊欄位") || strings.Contains(screenBody, "已轉換狀態") || transitionWrites != 0 {
		t.Fatalf("expected 400 blocking screen-required transition with 0 writes, got %d writes=%d:\n%s", screenResp.StatusCode, transitionWrites, screenBody)
	}

	// Jira 403 rejection preserves original To Do status and shows reason without success banner
	rejResp := postForm(t, app, "/issues/ALP-1/transition", url.Values{"site_id": {"site-a"}, "project_id": {"100"}, "transition_id": {"21"}}, sess)
	rejBody := readBody(t, rejResp)
	if rejResp.StatusCode != 403 || !strings.Contains(rejBody, "Workflow condition failed") || !strings.Contains(rejBody, "To Do") || strings.Contains(rejBody, "已轉換狀態") {
		t.Fatalf("expected 403 preserving To Do status without success banner, got %d:\n%s", rejResp.StatusCode, rejBody)
	}
}

func TestScheduleMatchingAndNonMatchingIssuesToTargetSprint(t *testing.T) {
	scheduled := map[string]bool{}
	var addedToSprint51 []string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[{"id":51,"name":"Sprint 51","state":"active"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint/51/issue":
			// Board Filter only includes ALP-1 and ALP-10 (NOT ALP-11)
			issues := []map[string]any{
				{"key": "ALP-1", "fields": map[string]any{"summary": "Initial Board Card", "status": map[string]any{"name": "To Do"}, "project": map[string]any{"id": "100"}}},
			}
			if scheduled["ALP-10"] {
				issues = append(issues, map[string]any{"key": "ALP-10", "fields": map[string]any{"summary": "Matches Board Filter", "status": map[string]any{"name": "To Do"}, "project": map[string]any{"id": "100"}}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"total": len(issues), "issues": issues})
		case "/ex/jira/site-a/rest/agile/1.0/sprint/51/issue":
			if r.Method != "POST" {
				http.Error(w, "method not allowed", 405)
				return
			}
			var body struct {
				Issues []string `json:"issues"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			for _, k := range body.Issues {
				scheduled[k] = true
				addedToSprint51 = append(addedToSprint51, k)
			}
			w.WriteHeader(204)
		case "/ex/jira/site-a/rest/api/3/search/jql":
			fmt.Fprint(w, `{"isLast":true,"issues":[
				{"key":"ALP-10","fields":{"summary":"Matches Board Filter","status":{"name":"To Do"},"project":{"id":"100"}}},
				{"key":"ALP-11","fields":{"summary":"Outside Board Filter","status":{"name":"To Do"},"project":{"id":"100"}}}
			]}`)
		case "/ex/jira/site-a/rest/api/3/issue/ALP-10":
			fmt.Fprint(w, `{"key":"ALP-10","fields":{"summary":"Matches Board Filter","project":{"id":"100"},"status":{"name":"To Do"}}}`)
		case "/ex/jira/site-a/rest/api/3/issue/ALP-11":
			fmt.Fprint(w, `{"key":"ALP-11","fields":{"summary":"Outside Board Filter","project":{"id":"100"},"status":{"name":"To Do"}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)
	visit(t, app, "/", sess)
	postForm(t, app, "/search", url.Values{"mode": {"jql"}, "jql": {"status = \"To Do\""}}, sess)

	// Schedule both ALP-10 (matches board filter) and ALP-11 (does not match board filter) into Sprint 51
	for _, key := range []string{"ALP-10", "ALP-11"} {
		drawer := readBody(t, visit(t, app, "/issues/"+key, sess))
		if !strings.Contains(drawer, "加入 Sprint：Sprint 51") {
			t.Fatalf("%s: expected target sprint name on schedule button, got:\n%s", key, drawer)
		}
		resp := postForm(t, app, "/issues/"+key+"/sprint", url.Values{
			"site_id":    {"site-a"},
			"project_id": {"100"},
			"sprint_id":  {"51"},
		}, sess)
		body := readBody(t, resp)
		if resp.StatusCode != 200 || !strings.Contains(body, "已加入") || !strings.Contains(body, "Sprint 51") {
			t.Fatalf("%s: expected schedule success with target Sprint 51, got %d:\n%s", key, resp.StatusCode, body)
		}
	}
	if len(addedToSprint51) != 2 {
		t.Fatalf("expected 2 issues added to Sprint 51, got %v", addedToSprint51)
	}

	boardSection := func(html string) string {
		start := strings.Index(html, `aria-label="Sprint 看板"`)
		if start < 0 {
			t.Fatalf("missing sprint board section in:\n%s", html)
		}
		end := strings.Index(html[start:], `</section>`)
		if end < 0 {
			t.Fatalf("unterminated sprint board section in:\n%s", html)
		}
		return html[start : start+end]
	}

	// Returning to board keeps old cached view (only Initial Board Card inside board section)
	postForm(t, app, "/drawer/close", nil, sess)
	boardHTMLBefore := boardSection(readBody(t, visit(t, app, "/", sess)))
	if !strings.Contains(boardHTMLBefore, "ALP-1") || strings.Contains(boardHTMLBefore, "ALP-10") || strings.Contains(boardHTMLBefore, "ALP-11") {
		t.Fatalf("expected cached board view preserved before manual reload, got:\n%s", boardHTMLBefore)
	}

	// Manual reload shows ALP-10 (matches Board Filter) but NOT ALP-11 (outside Board Filter)
	postForm(t, app, "/board/reload", nil, sess)
	boardHTMLAfter := boardSection(readBody(t, visit(t, app, "/", sess)))
	if !strings.Contains(boardHTMLAfter, "ALP-1") || !strings.Contains(boardHTMLAfter, "ALP-10") || strings.Contains(boardHTMLAfter, "ALP-11") {
		t.Fatalf("expected only board-filter-matching ALP-10 visible after reload, got:\n%s", boardHTMLAfter)
	}
}

func TestScheduleRequiresTargetSprintBlocksCrossScopeAndSurfacesFailure(t *testing.T) {
	sprintsJSON := `{"isLast":true,"values":[]}`
	sprintWrites := 0
	rejectWrite := false

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]},{"id":"site-b","name":"Beta Site","url":"https://beta.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, sprintsJSON)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint/52/issue":
			fmt.Fprint(w, `{"total":0,"issues":[]}`)
		case "/ex/jira/site-a/rest/api/3/issue/ALP-10":
			fmt.Fprint(w, `{"key":"ALP-10","fields":{"summary":"Candidate 10","project":{"id":"100"},"status":{"name":"To Do"}}}`)
		case "/ex/jira/site-a/rest/api/3/issue/OTH-9":
			fmt.Fprint(w, `{"key":"OTH-9","fields":{"summary":"Other project","project":{"id":"200"},"status":{"name":"To Do"}}}`)
		case "/ex/jira/site-a/rest/agile/1.0/sprint/51/issue", "/ex/jira/site-a/rest/agile/1.0/sprint/52/issue", "/ex/jira/site-b/rest/agile/1.0/sprint/52/issue":
			sprintWrites++
			if rejectWrite {
				w.WriteHeader(403)
				fmt.Fprint(w, `{"errorMessages":["Sprint permission denied"]}`)
				return
			}
			w.WriteHeader(204)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)
	visit(t, app, "/", sess)

	// 0 active sprints -> disabled in drawer, direct POST returns 400 with 0 Jira writes
	d0 := readBody(t, visit(t, app, "/issues/ALP-10", sess))
	if !strings.Contains(d0, "目前沒有進行中的 Sprint") || strings.Contains(d0, `action="/issues/ALP-10/sprint"`) {
		t.Fatalf("expected disabled sprint schedule when 0 active sprints:\n%s", d0)
	}
	if resp := postForm(t, app, "/issues/ALP-10/sprint", url.Values{"site_id": {"site-a"}, "project_id": {"100"}, "sprint_id": {"51"}}, sess); resp.StatusCode != 400 {
		t.Fatalf("expected 400 with 0 active sprints, got %d", resp.StatusCode)
	}

	// 2 active sprints before selection -> disabled in drawer, direct POST returns 400 with 0 Jira writes
	sprintsJSON = `{"isLast":true,"values":[{"id":51,"name":"Sprint 51","state":"active"},{"id":52,"name":"Sprint 52","state":"active"}]}`
	postForm(t, app, "/board/reload", nil, sess)
	d2 := readBody(t, visit(t, app, "/issues/ALP-10", sess))
	if !strings.Contains(d2, "請先在看板選擇目標 Sprint") || strings.Contains(d2, `action="/issues/ALP-10/sprint"`) {
		t.Fatalf("expected disabled sprint schedule when 2 active sprints unselected:\n%s", d2)
	}
	if resp := postForm(t, app, "/issues/ALP-10/sprint", url.Values{"site_id": {"site-a"}, "project_id": {"100"}, "sprint_id": {"52"}}, sess); resp.StatusCode != 400 {
		t.Fatalf("expected 400 when target sprint not yet chosen, got %d", resp.StatusCode)
	}

	// Select Sprint 52 on board -> cross-site, cross-project, cross-project-issue, and wrong sprint_id all blocked (0 writes)
	postForm(t, app, "/board/sprint", url.Values{"sprint_id": {"52"}}, sess)
	if resp := postForm(t, app, "/issues/ALP-10/sprint", url.Values{"site_id": {"site-b"}, "project_id": {"100"}, "sprint_id": {"52"}}, sess); resp.StatusCode != 400 {
		t.Fatalf("expected 400 for cross-site schedule, got %d", resp.StatusCode)
	}
	if resp := postForm(t, app, "/issues/ALP-10/sprint", url.Values{"site_id": {"site-a"}, "project_id": {"200"}, "sprint_id": {"52"}}, sess); resp.StatusCode != 400 {
		t.Fatalf("expected 400 for cross-project schedule, got %d", resp.StatusCode)
	}
	if resp := postForm(t, app, "/issues/OTH-9/sprint", url.Values{"site_id": {"site-a"}, "project_id": {"100"}, "sprint_id": {"52"}}, sess); resp.StatusCode != 403 {
		t.Fatalf("expected 403 for cross-project issue schedule, got %d", resp.StatusCode)
	}
	if resp := postForm(t, app, "/issues/ALP-10/sprint", url.Values{"site_id": {"site-a"}, "project_id": {"100"}, "sprint_id": {"51"}}, sess); resp.StatusCode != 400 {
		t.Fatalf("expected 400 for mismatched sprint_id, got %d", resp.StatusCode)
	}
	if sprintWrites != 0 {
		t.Fatalf("expected zero Jira sprint writes for blocked requests, got %d", sprintWrites)
	}

	// Jira 403 rejection shows error without success notice
	rejectWrite = true
	rejResp := postForm(t, app, "/issues/ALP-10/sprint", url.Values{"site_id": {"site-a"}, "project_id": {"100"}, "sprint_id": {"52"}}, sess)
	rejBody := readBody(t, rejResp)
	if rejResp.StatusCode != 403 || !strings.Contains(rejBody, "Sprint permission denied") || strings.Contains(rejBody, "已加入 Sprint") {
		t.Fatalf("expected 403 error without success notice, got %d:\n%s", rejResp.StatusCode, rejBody)
	}
}

func TestCreateIssueFromBoardAndListSprintDefaults(t *testing.T) {
	createdCount := 0
	var sprintAdds []string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[{"id":51,"name":"Sprint 51","state":"active"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint/51/issue":
			fmt.Fprint(w, `{"total":0,"issues":[]}`)
		case "/ex/jira/site-a/rest/api/3/issue/createmeta/100/issuetypes":
			fmt.Fprint(w, `{"issueTypes":[{"id":"10001","name":"Story","subtask":false}]}`)
		case "/ex/jira/site-a/rest/api/3/issue/createmeta/100/issuetypes/10001":
			fmt.Fprint(w, `{"fields":[{"fieldId":"summary","name":"Summary","required":true,"schema":{"type":"string","system":"summary"}}]}`)
		case "/ex/jira/site-a/rest/api/3/issue":
			createdCount++
			w.WriteHeader(201)
			fmt.Fprintf(w, `{"id":"%d","key":"ALP-%d"}`, 500+createdCount, 50+createdCount)
		case "/ex/jira/site-a/rest/agile/1.0/sprint/51/issue":
			var body struct {
				Issues []string `json:"issues"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			sprintAdds = append(sprintAdds, body.Issues...)
			w.WriteHeader(204)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)
	visit(t, app, "/", sess)

	// Opening create form from board pre-checks target Sprint 51
	boardCreate := readBody(t, visit(t, app, "/?create_from=board", sess))
	if !strings.Contains(boardCreate, "Sprint 51") || !strings.Contains(boardCreate, `name="add_to_sprint" value="1" checked`) {
		t.Fatalf("expected board create entry to pre-select Sprint 51, got:\n%s", boardCreate)
	}

	// Opening create form from list leaves add_to_sprint unchecked
	listCreate := readBody(t, visit(t, app, "/?create_from=list", sess))
	if !strings.Contains(listCreate, "Sprint 51") || !strings.Contains(listCreate, `name="add_to_sprint" value="1">`) || strings.Contains(listCreate, `name="add_to_sprint" value="1" checked`) {
		t.Fatalf("expected list create entry to leave Sprint 51 unchecked, got:\n%s", listCreate)
	}

	// Create without scheduling -> only creates issue, does not call sprint API
	resp1 := postForm(t, app, "/issues", url.Values{
		"site_id":    {"site-a"},
		"project_id": {"100"},
		"issue_type": {"10001"},
		"summary":    {"Unscheduled from list"},
	}, sess)
	if resp1.StatusCode != 200 || createdCount != 1 || len(sprintAdds) != 0 {
		t.Fatalf("expected unscheduled create only, status=%d created=%d sprintAdds=%v", resp1.StatusCode, createdCount, sprintAdds)
	}

	// Create with add_to_sprint=1 -> creates issue AND adds to Sprint 51
	resp2 := postForm(t, app, "/issues", url.Values{
		"site_id":       {"site-a"},
		"project_id":    {"100"},
		"issue_type":    {"10001"},
		"summary":       {"Scheduled from board"},
		"add_to_sprint": {"1"},
		"sprint_id":     {"51"},
	}, sess)
	body2 := readBody(t, resp2)
	if resp2.StatusCode != 200 || createdCount != 2 || len(sprintAdds) != 1 || sprintAdds[0] != "ALP-52" || !strings.Contains(body2, "ALP-52") || !strings.Contains(body2, "Sprint 51") {
		t.Fatalf("expected scheduled create in Sprint 51, status=%d created=%d sprintAdds=%v:\n%s", resp2.StatusCode, createdCount, sprintAdds, body2)
	}
}

func TestCreateIssuePartialFailureRetrySchedulesSameIssueWithoutDuplicate(t *testing.T) {
	createdCount := 0
	failSprint := true
	var retriedIssues []string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[{"id":51,"name":"Sprint 51","state":"active"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint/51/issue":
			fmt.Fprint(w, `{"total":0,"issues":[]}`)
		case "/ex/jira/site-a/rest/api/3/issue/createmeta/100/issuetypes":
			fmt.Fprint(w, `{"issueTypes":[{"id":"10001","name":"Story","subtask":false}]}`)
		case "/ex/jira/site-a/rest/api/3/issue/createmeta/100/issuetypes/10001":
			fmt.Fprint(w, `{"fields":[{"fieldId":"summary","name":"Summary","required":true,"schema":{"type":"string","system":"summary"}}]}`)
		case "/ex/jira/site-a/rest/api/3/issue":
			createdCount++
			w.WriteHeader(201)
			fmt.Fprint(w, `{"id":"600","key":"ALP-60"}`)
		case "/ex/jira/site-a/rest/agile/1.0/sprint/51/issue":
			var body struct {
				Issues []string `json:"issues"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			retriedIssues = append(retriedIssues, body.Issues...)
			if failSprint {
				w.WriteHeader(503)
				fmt.Fprint(w, `{"errorMessages":["Sprint service temporarily down"]}`)
				return
			}
			w.WriteHeader(204)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)
	visit(t, app, "/", sess)

	// Step 1: Create succeeds (ALP-60) but add-to-sprint fails (503) -> shows key, Jira link, target Sprint 51, error, and retry button
	resp := postForm(t, app, "/issues", url.Values{
		"site_id":       {"site-a"},
		"project_id":    {"100"},
		"issue_type":    {"10001"},
		"summary":       {"Partial failure issue"},
		"add_to_sprint": {"1"},
		"sprint_id":     {"51"},
	}, sess)
	body := readBody(t, resp)
	if resp.StatusCode != 502 || !strings.Contains(body, "ALP-60") || !strings.Contains(body, `href="https://alpha.atlassian.net/browse/ALP-60"`) || !strings.Contains(body, "Sprint 51") || !strings.Contains(body, "Sprint service temporarily down") || !strings.Contains(body, `action="/issues/retry-sprint"`) {
		t.Fatalf("expected partial failure notice with key, link, sprint, error, and retry form, got %d:\n%s", resp.StatusCode, body)
	}

	// Step 1b: Reloading / while retry is pending still displays the failure reason and retry form
	reloaded := readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(reloaded, "ALP-60") || !strings.Contains(reloaded, "Sprint service temporarily down") || !strings.Contains(reloaded, `action="/issues/retry-sprint"`) {
		t.Fatalf("expected persisted retry reason on reload, got:\n%s", reloaded)
	}

	// Step 2: Retry with mismatched key/sprint is rejected with 400
	if bad := postForm(t, app, "/issues/retry-sprint", url.Values{"site_id": {"site-a"}, "project_id": {"100"}, "issue_key": {"ALP-99"}, "sprint_id": {"51"}}, sess); bad.StatusCode != 400 {
		t.Fatalf("expected 400 for mismatched retry key, got %d", bad.StatusCode)
	}

	// Step 3: Retry succeeds -> adds same ALP-60 to Sprint 51, total issues created remains 1
	failSprint = false
	retryResp := postForm(t, app, "/issues/retry-sprint", url.Values{
		"site_id":    {"site-a"},
		"project_id": {"100"},
		"issue_key":  {"ALP-60"},
		"sprint_id":  {"51"},
	}, sess)
	retryBody := readBody(t, retryResp)
	if retryResp.StatusCode != 200 || !strings.Contains(retryBody, "ALP-60") || !strings.Contains(retryBody, "Sprint 51") || strings.Contains(retryBody, `action="/issues/retry-sprint"`) {
		t.Fatalf("expected retry success clearing retry banner, got %d:\n%s", retryResp.StatusCode, retryBody)
	}
	if createdCount != 1 {
		t.Fatalf("retry must NOT create a second issue, createdCount=%d", createdCount)
	}
	if len(retriedIssues) != 2 || retriedIssues[0] != "ALP-60" || retriedIssues[1] != "ALP-60" {
		t.Fatalf("expected both sprint attempts to target ALP-60, got %v", retriedIssues)
	}
}

func TestCreateIssueWithZeroAndTwoActiveSprints(t *testing.T) {
	sprintsJSON := `{"isLast":true,"values":[]}`
	var sprint52Adds []string
	createdCount := 0

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, sprintsJSON)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint/52/issue":
			fmt.Fprint(w, `{"total":0,"issues":[]}`)
		case "/ex/jira/site-a/rest/api/3/issue/createmeta/100/issuetypes":
			fmt.Fprint(w, `{"issueTypes":[{"id":"10001","name":"Story","subtask":false}]}`)
		case "/ex/jira/site-a/rest/api/3/issue/createmeta/100/issuetypes/10001":
			fmt.Fprint(w, `{"fields":[{"fieldId":"summary","name":"Summary","required":true,"schema":{"type":"string","system":"summary"}}]}`)
		case "/ex/jira/site-a/rest/api/3/issue":
			createdCount++
			w.WriteHeader(201)
			fmt.Fprintf(w, `{"id":"%d","key":"ALP-%d"}`, 700+createdCount, 70+createdCount)
		case "/ex/jira/site-a/rest/agile/1.0/sprint/52/issue":
			var body struct {
				Issues []string `json:"issues"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			sprint52Adds = append(sprint52Adds, body.Issues...)
			w.WriteHeader(204)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)

	// 0 active sprints -> no sprint checkbox, unscheduled issue creation succeeds
	p0 := readBody(t, visit(t, app, "/?create_from=board", sess))
	if !strings.Contains(p0, "目前無目標 Sprint") || strings.Contains(p0, `name="add_to_sprint"`) {
		t.Fatalf("expected no target sprint when 0 active sprints:\n%s", p0)
	}
	if resp := postForm(t, app, "/issues", url.Values{"site_id": {"site-a"}, "project_id": {"100"}, "issue_type": {"10001"}, "summary": {"No sprint issue"}}, sess); resp.StatusCode != 200 || createdCount != 1 {
		t.Fatalf("expected unscheduled create with 0 active sprints, status=%d created=%d", resp.StatusCode, createdCount)
	}

	// 2 active sprints unselected -> no target sprint until user selects Sprint 52 on board
	sprintsJSON = `{"isLast":true,"values":[{"id":51,"name":"Sprint 51","state":"active"},{"id":52,"name":"Sprint 52","state":"active"}]}`
	postForm(t, app, "/board/reload", nil, sess)
	p2Unselected := readBody(t, visit(t, app, "/?create_from=board", sess))
	if strings.Contains(p2Unselected, `name="add_to_sprint"`) {
		t.Fatalf("expected no target sprint before selecting among 2 active sprints:\n%s", p2Unselected)
	}

	// Select Sprint 52 -> board create entry pre-selects Sprint 52 and schedules into Sprint 52
	postForm(t, app, "/board/sprint", url.Values{"sprint_id": {"52"}}, sess)
	p2Selected := readBody(t, visit(t, app, "/?create_from=board", sess))
	if !strings.Contains(p2Selected, "加入目標 Sprint：Sprint 52") || !strings.Contains(p2Selected, `name="add_to_sprint" value="1" checked`) {
		t.Fatalf("expected Sprint 52 pre-selected after choosing on board:\n%s", p2Selected)
	}
	resp := postForm(t, app, "/issues", url.Values{
		"site_id":       {"site-a"},
		"project_id":    {"100"},
		"issue_type":    {"10001"},
		"summary":       {"In Sprint 52"},
		"add_to_sprint": {"1"},
		"sprint_id":     {"52"},
	}, sess)
	if resp.StatusCode != 200 || len(sprint52Adds) != 1 || sprint52Adds[0] != "ALP-72" {
		t.Fatalf("expected ALP-72 added to Sprint 52, status=%d adds=%v", resp.StatusCode, sprint52Adds)
	}
}

func boardSection(t *testing.T, html string) string {
	t.Helper()
	start := strings.Index(html, `aria-label="Sprint 看板"`)
	if start < 0 {
		t.Fatalf("missing sprint board section in:\n%s", html)
	}
	end := strings.Index(html[start:], `</section>`)
	if end < 0 {
		t.Fatalf("unterminated sprint board section in:\n%s", html)
	}
	return html[start : start+end]
}

func TestFullReuseAcceptanceJourney(t *testing.T) {
	// Stateful fake Jira simulating a complete single-tab reuse workflow on ALP-83 from a candidate batch
	type fakeIssue struct {
		key        string
		summary    string
		status     string
		assigneeID string
		assignee   string
		priorityID string
		priority   string
		points     float64
		inSprint51 bool
	}
	issues := map[string]*fakeIssue{
		"ALP-1": {
			key: "ALP-1", summary: "Existing Sprint Card", status: "To Do",
			assigneeID: "u-2", assignee: "Bob", priorityID: "3", priority: "Medium",
			points: 2, inSprint51: true,
		},
		"ALP-81": {key: "ALP-81", summary: "Candidate 81", status: "To Do", priorityID: "3", priority: "Medium"},
		"ALP-82": {key: "ALP-82", summary: "Candidate 82", status: "To Do", priorityID: "3", priority: "Medium"},
		"ALP-83": {
			key: "ALP-83", summary: "Pre-created Automation Ticket", status: "To Do",
			priorityID: "3", priority: "Medium", points: 1, inSprint51: false,
		},
		"ALP-84": {key: "ALP-84", summary: "Candidate 84", status: "To Do", priorityID: "3", priority: "Medium"},
	}
	searchCalls := 0
	var lastPutFields map[string]any
	var lastTransitionID string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-accept","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-pm"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[{"id":51,"name":"Sprint 51","state":"active"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/configuration":
			fmt.Fprint(w, `{"estimation":{"type":"field","field":{"fieldId":"customfield_10016","displayName":"Story Points"}}}`)
		case "/ex/jira/site-a/rest/api/3/field":
			fmt.Fprint(w, `[{"id":"customfield_10020","name":"Sprint","schema":{"custom":"com.pyxis.greenhopper.jira:gh-sprint"}}]`)
		case "/ex/jira/site-a/rest/api/3/user/assignable/search":
			fmt.Fprint(w, `[{"accountId":"u-1","displayName":"Alice"},{"accountId":"u-2","displayName":"Bob"}]`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint/51/issue":
			var boardIssues []map[string]any
			for _, k := range []string{"ALP-1", "ALP-83"} {
				it := issues[k]
				if !it.inSprint51 {
					continue
				}
				fields := map[string]any{
					"summary":           it.summary,
					"status":            map[string]any{"name": it.status},
					"project":           map[string]any{"id": "100"},
					"customfield_10016": it.points,
				}
				if it.assignee != "" {
					fields["assignee"] = map[string]any{"accountId": it.assigneeID, "displayName": it.assignee}
				}
				boardIssues = append(boardIssues, map[string]any{"key": it.key, "fields": fields})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"total": len(boardIssues), "issues": boardIssues})
		case "/ex/jira/site-a/rest/api/3/search/jql":
			searchCalls++
			var batch []map[string]any
			for _, k := range []string{"ALP-81", "ALP-82", "ALP-83", "ALP-84"} {
				it := issues[k]
				fields := map[string]any{
					"summary": it.summary,
					"status":  map[string]any{"name": it.status},
					"project": map[string]any{"id": "100"},
				}
				if it.assignee != "" {
					fields["assignee"] = map[string]any{"displayName": it.assignee}
				}
				batch = append(batch, map[string]any{"key": it.key, "fields": fields})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"isLast": true, "issues": batch})
		case "/ex/jira/site-a/rest/api/3/issue/ALP-83/editmeta":
			fmt.Fprint(w, `{"fields":{
				"summary":{"name":"Summary","schema":{"type":"string","system":"summary"}},
				"description":{"name":"Description","schema":{"type":"doc","system":"description"}},
				"assignee":{"name":"Assignee","schema":{"type":"user","system":"assignee"}},
				"priority":{"name":"Priority","schema":{"type":"priority","system":"priority"},"allowedValues":[{"id":"2","name":"High"},{"id":"3","name":"Medium"}]},
				"customfield_10016":{"name":"Story Points","schema":{"type":"number"}}
			}}`)
		case "/ex/jira/site-a/rest/api/3/issue/ALP-83":
			it := issues["ALP-83"]
			if r.Method == "PUT" {
				var payload struct {
					Fields map[string]any `json:"fields"`
				}
				_ = json.NewDecoder(r.Body).Decode(&payload)
				lastPutFields = payload.Fields
				if s, ok := payload.Fields["summary"].(string); ok {
					it.summary = s
				}
				if asg, ok := payload.Fields["assignee"].(map[string]any); ok {
					if id, _ := asg["accountId"].(string); id == "u-1" {
						it.assigneeID, it.assignee = "u-1", "Alice"
					}
				}
				if pts, ok := payload.Fields["customfield_10016"].(float64); ok {
					it.points = pts
				}
				w.WriteHeader(204)
				return
			}
			fields := map[string]any{
				"summary":           it.summary,
				"project":           map[string]any{"id": "100"},
				"status":            map[string]any{"name": it.status},
				"priority":          map[string]any{"id": it.priorityID, "name": it.priority},
				"customfield_10016": it.points,
				"description": map[string]any{
					"type": "doc", "version": 1,
					"content": []any{map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": "Keep rich text", "marks": []any{map[string]any{"type": "strong"}}}}}},
				},
			}
			if it.assignee != "" {
				fields["assignee"] = map[string]any{"accountId": it.assigneeID, "displayName": it.assignee}
			}
			if it.inSprint51 {
				fields["customfield_10020"] = []any{map[string]any{"id": 51, "name": "Sprint 51", "state": "active"}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"key": it.key, "fields": fields})
		case "/ex/jira/site-a/rest/api/3/issue/ALP-83/transitions":
			it := issues["ALP-83"]
			if r.Method == "POST" {
				var body struct {
					Transition struct {
						ID string `json:"id"`
					} `json:"transition"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				lastTransitionID = body.Transition.ID
				if body.Transition.ID != "21" {
					http.Error(w, "unexpected transition id", 400)
					return
				}
				it.status = "In Review"
				w.WriteHeader(204)
				return
			}
			if it.status == "To Do" {
				fmt.Fprint(w, `{"transitions":[{"id":"21","name":"Start Review","hasScreen":false,"to":{"name":"In Review"},"fields":{}}]}`)
				return
			}
			fmt.Fprint(w, `{"transitions":[{"id":"31","name":"Done","hasScreen":false,"to":{"name":"Done"},"fields":{}}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/sprint/51/issue":
			issues["ALP-83"].inSprint51 = true
			w.WriteHeader(204)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")

	// 1. Select site -> project -> Scrum Board
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)
	visit(t, app, "/", sess)

	// 2. Save & run project shortcut -> loads candidate batch (ALP-81..ALP-84)
	postForm(t, app, "/shortcuts", url.Values{"name": {"候選票"}, "type": {"jql"}, "jql": {"assignee is EMPTY"}}, sess)
	searchPage := readBody(t, visit(t, app, "/search", sess))
	re := regexp.MustCompile(`action="/shortcuts/([0-9a-f-]{36})/run"[^>]*>\s*<button[^>]*>候選票</button>`)
	m := re.FindStringSubmatch(searchPage)
	if len(m) != 2 {
		t.Fatalf("missing shortcut button on search page:\n%s", searchPage)
	}
	postForm(t, app, "/shortcuts/"+m[1]+"/run", nil, sess)
	if searchCalls != 1 {
		t.Fatalf("expected 1 search call from shortcut, got %d", searchCalls)
	}

	// 3. Open ALP-83 in single-tab drawer (X-Mini-Jira-Drawer: 1)
	openReq := httptest.NewRequest("GET", "/issues/ALP-83", nil)
	openReq.Header.Set("X-Mini-Jira-Drawer", "1")
	openReq.AddCookie(sess)
	openResp, err := app.Test(openReq)
	if err != nil {
		t.Fatal(err)
	}
	openBody := readBody(t, openResp)
	openResp.Body.Close()
	if openResp.StatusCode != 200 || !strings.Contains(openBody, "ALP-83") || !strings.Contains(openBody, "Keep rich text") {
		t.Fatalf("expected ALP-83 drawer opened, got %d:\n%s", openResp.StatusCode, openBody)
	}

	// 4. Edit fields (summary, assignee, points=5) -> preserves original key & rich-text description
	editReq := httptest.NewRequest("POST", "/issues/ALP-83/edit", strings.NewReader(url.Values{
		"site_id":      {"site-a"},
		"project_id":   {"100"},
		"summary":      {"Reused Payment Fix"},
		"assignee":     {"u-1"},
		"priority":     {"3"},
		"story_points": {"5"},
	}.Encode()))
	editReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	editReq.Header.Set("X-Mini-Jira-Drawer", "1")
	editReq.AddCookie(sess)
	editResp, err := app.Test(editReq)
	if err != nil {
		t.Fatal(err)
	}
	editResp.Body.Close()
	if editResp.StatusCode != 200 || lastPutFields["description"] != nil || lastPutFields["summary"] != "Reused Payment Fix" || lastPutFields["customfield_10016"] != float64(5) {
		t.Fatalf("expected diff-only edit preserving rich description, status=%d fields=%#v", editResp.StatusCode, lastPutFields)
	}

	// 5. Add ALP-83 to target Sprint 51 -> verify confirmation with target sprint name
	sprintResp := postForm(t, app, "/issues/ALP-83/sprint", url.Values{
		"site_id":    {"site-a"},
		"project_id": {"100"},
		"sprint_id":  {"51"},
	}, sess)
	sprintBody := readBody(t, sprintResp)
	if sprintResp.StatusCode != 200 || !strings.Contains(sprintBody, "已加入 Sprint：Sprint 51") {
		t.Fatalf("expected 200 scheduling ALP-83 into Sprint 51, got %d:\n%s", sprintResp.StatusCode, sprintBody)
	}

	// 6. Transition ALP-83 to In Review -> verify transition ID "21" and status feedback
	trResp := postForm(t, app, "/issues/ALP-83/transition", url.Values{
		"site_id":       {"site-a"},
		"project_id":    {"100"},
		"transition_id": {"21"},
	}, sess)
	trBody := readBody(t, trResp)
	if trResp.StatusCode != 200 || lastTransitionID != "21" || !strings.Contains(trBody, "已轉換狀態為 In Review") {
		t.Fatalf("expected 200 transitioning ALP-83 via id 21, got %d id=%q:\n%s", trResp.StatusCode, lastTransitionID, trBody)
	}

	// 7. Close drawer & check cached board unchanged + search row reflects updated title/assignee/status/sprint without re-query
	postForm(t, app, "/drawer/close", url.Values{"return_to": {"search"}}, sess)
	beforeReloadBoard := readBody(t, visit(t, app, "/", sess))
	beforeReloadSearch := readBody(t, visit(t, app, "/search", sess))
	if searchCalls != 1 {
		t.Fatalf("reuse flow must not re-query search list, searchCalls=%d", searchCalls)
	}
	if strings.Contains(boardSection(t, beforeReloadBoard), "ALP-83") {
		t.Fatalf("cached board must remain unchanged before manual reload")
	}
	for _, want := range []string{"ALP-81", "ALP-84", "Reused Payment Fix", "Alice", "In Review", "Sprint 51"} {
		if !strings.Contains(beforeReloadSearch, want) {
			t.Fatalf("expected %q in preserved search list after closing drawer", want)
		}
	}

	// 8. Manual reload board -> ALP-83 now visible with reused Key, new title, Alice, 點數：5, In Review, Sprint 51
	postForm(t, app, "/board/reload", nil, sess)
	afterReload := readBody(t, visit(t, app, "/", sess))
	boardHTML := boardSection(t, afterReload)
	for _, want := range []string{"Sprint 51", "ALP-83", "Reused Payment Fix", "Alice", "點數：5", "In Review"} {
		if !strings.Contains(boardHTML, want) {
			t.Fatalf("expected %q on reloaded board, got:\n%s", want, boardHTML)
		}
	}
}

func TestLoadDotEnvAndPort9001(t *testing.T) {
	if port != "9001" || callbackURL != "http://localhost:9001/oauth/callback" {
		t.Fatalf("expected port 9001, got port=%q callbackURL=%q", port, callbackURL)
	}
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	content := "# comment\nATLASSIAN_CLIENT_ID=\"cid-from-file\"\nexport ATLASSIAN_CLIENT_SECRET='sec-from-file'\n"
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ATLASSIAN_CLIENT_ID", "")
	t.Setenv("ATLASSIAN_CLIENT_SECRET", "")
	loadDotEnv(envPath)
	if got := os.Getenv("ATLASSIAN_CLIENT_ID"); got != "cid-from-file" {
		t.Fatalf("expected cid-from-file, got %q", got)
	}
	if got := os.Getenv("ATLASSIAN_CLIENT_SECRET"); got != "sec-from-file" {
		t.Fatalf("expected sec-from-file, got %q", got)
	}
}

func TestSprintBoardFollowsJiraColumnConfigOrder(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[{"id":51,"name":"Sprint 51","state":"active"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/configuration":
			fmt.Fprint(w, `{
				"columnConfig":{"columns":[
					{"name":"To Do","statuses":[{"id":"1"}]},
					{"name":"In Progress","statuses":[{"id":"2"}]},
					{"name":"In Review","statuses":[{"id":"3"}]},
					{"name":"Done","statuses":[{"id":"4"}]}
				]}
			}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint/51/issue":
			// Issues returned out of workflow order (Done before To Do, no In Review card)
			fmt.Fprint(w, `{"total":2,"issues":[
				{"key":"ALP-2","fields":{"summary":"Finished","status":{"id":"4","name":"Done"},"project":{"id":"100"}}},
				{"key":"ALP-1","fields":{"summary":"Not started","status":{"id":"1","name":"To Do"},"project":{"id":"100"}}}
			]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)

	boardHTML := boardSection(t, readBody(t, visit(t, app, "/", sess)))
	iTodo := strings.Index(boardHTML, ">To Do<")
	iProg := strings.Index(boardHTML, ">In Progress<")
	iRev := strings.Index(boardHTML, ">In Review<")
	iDone := strings.Index(boardHTML, ">Done<")
	if !(iTodo >= 0 && iTodo < iProg && iProg < iRev && iRev < iDone) {
		t.Fatalf("expected Jira column order To Do -> In Progress -> In Review -> Done, got indices %d %d %d %d:\n%s", iTodo, iProg, iRev, iDone, boardHTML)
	}
}

func TestMenuNavigationSplitsBoardAndSearchPages(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[{"id":51,"name":"Sprint 51","state":"active"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint/51/issue":
			fmt.Fprint(w, `{"total":1,"issues":[{"key":"ALP-1","fields":{"summary":"Board card","status":{"id":"1","name":"To Do"},"project":{"id":"100"}}}]}`)
		case "/ex/jira/site-a/rest/api/3/filter/my":
			fmt.Fprint(w, `[{"id":"77","name":"My Filter","jql":"status = Open"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)

	// Board page ("/") shows menu + Sprint board, does NOT render search section or open create modal
	boardPage := readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(boardPage, `href="/search"`) || !strings.Contains(boardPage, `class="sprint-board"`) || !strings.Contains(boardPage, `open-create-modal`) {
		t.Fatalf("expected menu, sprint board, and create modal trigger on /, got:\n%s", boardPage)
	}
	if strings.Contains(boardPage, `class="issue-search"`) || strings.Contains(boardPage, `class="create-modal-form"`) {
		t.Fatalf("board page should not render search section or inline create form:\n%s", boardPage)
	}

	// Search page ("/search") shows menu + search section, does NOT render Sprint board
	searchPage := readBody(t, visit(t, app, "/search", sess))
	if !strings.Contains(searchPage, `class="issue-search"`) || !strings.Contains(searchPage, "My Filter") {
		t.Fatalf("expected search section and filters on /search, got:\n%s", searchPage)
	}
	if strings.Contains(searchPage, `class="sprint-board"`) {
		t.Fatalf("search page should not render sprint board:\n%s", searchPage)
	}

	// Switching board from /search preserves /search via return_to
	resp := postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}, "return_to": {"search"}}, sess)
	if resp.StatusCode/100 != 3 || resp.Header.Get("Location") != "/search" {
		t.Fatalf("expected redirect back to /search, got %d loc=%q", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestCreateModalAndPriorityFallbackWhenOmittedFromCreateScreen(t *testing.T) {
	var createdFields map[string]any
	var updatedFields map[string]any
	var updatedKey string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case r.URL.Path == "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case r.URL.Path == "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/createmeta/100/issuetypes":
			fmt.Fprint(w, `{"issueTypes":[{"id":"10001","name":"Task","subtask":false}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/createmeta/100/issuetypes/10001":
			// Priority intentionally omitted from Jira Create screen
			fmt.Fprint(w, `{"fields":[{"fieldId":"summary","name":"Summary","required":true,"schema":{"type":"string","system":"summary"}}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/priority":
			fmt.Fprint(w, `[{"id":"1","name":"Highest"},{"id":"2","name":"High"},{"id":"3","name":"Medium"}]`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue" && r.Method == http.MethodPost:
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			createdFields, _ = payload["fields"].(map[string]any)
			w.WriteHeader(201)
			fmt.Fprint(w, `{"id":"1001","key":"ALP-99"}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-99" && r.Method == http.MethodPut:
			updatedKey = "ALP-99"
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			updatedFields, _ = payload["fields"].(map[string]any)
			w.WriteHeader(204)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)

	// Open create modal via AJAX header -> returns partial with Priority options from /rest/api/3/priority
	req := httptest.NewRequest(http.MethodGet, "/issues/new?return_to=board", nil)
	req.Header.Set(modalHeader, "1")
	req.AddCookie(sess)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	modalHTML := readBody(t, resp)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(modalHTML, `name="priority"`) || !strings.Contains(modalHTML, "Highest") || strings.Contains(modalHTML, "<html") {
		t.Fatalf("expected create modal partial with fallback priorities, got %d:\n%s", resp.StatusCode, modalHTML)
	}

	// Submit create modal with priority=2 -> creates without priority on create screen, then updates priority via PUT
	formBody := url.Values{
		"site_id":    {"site-a"},
		"project_id": {"100"},
		"issue_type": {"10001"},
		"summary":    {"Urgent task"},
		"priority":   {"2"},
	}.Encode()
	postReq := httptest.NewRequest(http.MethodPost, "/issues", strings.NewReader(formBody))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postReq.Header.Set(modalHeader, "1")
	postReq.AddCookie(sess)
	postResp, err := app.Test(postReq)
	if err != nil {
		t.Fatal(err)
	}
	postHTML := readBody(t, postResp)
	postResp.Body.Close()
	if postResp.StatusCode != 200 || !strings.Contains(postHTML, "ALP-99") || strings.Contains(postHTML, "<html") {
		t.Fatalf("expected 200 modal partial with ALP-99, got %d:\n%s", postResp.StatusCode, postHTML)
	}
	if _, sentOnCreate := createdFields["priority"]; sentOnCreate {
		t.Fatalf("priority not on create screen must not be sent in POST /issue: %#v", createdFields)
	}
	priMap, _ := updatedFields["priority"].(map[string]any)
	if updatedKey != "ALP-99" || priMap["id"] != "2" {
		t.Fatalf("expected follow-up PUT /issue/ALP-99 with priority id=2, got key=%q fields=%#v", updatedKey, updatedFields)
	}
}

func TestEpicDisplayOnBoardSearchAndEditableInDrawer(t *testing.T) {
	var updatedFields map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case r.URL.Path == "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case r.URL.Path == "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[{"id":51,"name":"Sprint 51","state":"active"}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/agile/1.0/board/10/sprint/51/issue":
			fmt.Fprint(w, `{"total":2,"issues":[
				{"key":"ALP-1","fields":{"summary":"Checkout button","issuetype":{"name":"Task","hierarchyLevel":0},"status":{"id":"1","name":"To Do"},"project":{"id":"100"},"epic":{"key":"ALP-10","name":"Checkout Redesign"}}},
				{"key":"ALP-10","fields":{"summary":"Checkout Redesign Epic Card","issuetype":{"name":"Epic","hierarchyLevel":1},"status":{"id":"1","name":"To Do"},"project":{"id":"100"}}}
			]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/filter/my":
			fmt.Fprint(w, `[]`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/user/assignable/search":
			fmt.Fprint(w, `[{"accountId":"acc-alice","displayName":"Alice"}]`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/search/jql":
			var req struct {
				JQL string `json:"jql"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if strings.Contains(req.JQL, "issuetype = Epic") {
				fmt.Fprint(w, `{"isLast":true,"issues":[
					{"key":"ALP-10","fields":{"summary":"Checkout Redesign"}},
					{"key":"ALP-20","fields":{"summary":"Payments V2"}}
				]}`)
				return
			}
			fmt.Fprint(w, `{"isLast":true,"issues":[
				{"key":"ALP-1","fields":{"summary":"Checkout button","status":{"name":"To Do"},"project":{"id":"100"},"updated":"2026-12-10T05:05:12.345+0000","parent":{"key":"ALP-10","fields":{"summary":"Checkout Redesign"}}}}
			]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-1" && r.Method == http.MethodGet:
			fmt.Fprint(w, `{"key":"ALP-1","fields":{"summary":"Checkout button","status":{"name":"To Do"},"project":{"id":"100"},"parent":{"key":"ALP-10","fields":{"summary":"Checkout Redesign"}}}}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-1/editmeta":
			fmt.Fprint(w, `{"fields":{
				"summary":{"name":"Summary","schema":{"type":"string","system":"summary"}},
				"parent":{"name":"Parent","schema":{"type":"issuelink","system":"parent"}}
			}}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-1/transitions":
			fmt.Fprint(w, `{"transitions":[]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-1" && r.Method == http.MethodPut:
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			updatedFields, _ = payload["fields"].(map[string]any)
			w.WriteHeader(204)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)

	// 1. Sprint board card displays Epic, drawer edit link, external Jira link indicator, and excludes Epic-type issue cards
	boardBody := readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(boardBody, "ALP-10 Checkout Redesign") {
		t.Fatalf("expected Sprint board card to display Epic, got:\n%s", boardBody)
	}
	if strings.Contains(boardBody, "Checkout Redesign Epic Card") || strings.Contains(boardBody, `data-card-key="ALP-10"`) {
		t.Fatalf("Sprint board must not render Epic issue as a board card:\n%s", boardBody)
	}
	if !strings.Contains(boardBody, `href="/issues/ALP-1" class="board-card-edit open-drawer"`) || !strings.Contains(boardBody, `target="_blank" rel="noopener noreferrer" class="jira-ext-link" title="在新分頁開啟 Jira 原頁"`) {
		t.Fatalf("expected board card drawer trigger and external Jira link indicator, got:\n%s", boardBody)
	}

	// 2. Search results table displays Epic & Updated columns with sortable headers (excluding 操作)
	postForm(t, app, "/search", url.Values{"mode": {"jql"}, "jql": {"status = \"To Do\""}}, sess)
	searchBody := readBody(t, visit(t, app, "/search", sess))
	if !strings.Contains(searchBody, `data-sort-col="epic"`) || !strings.Contains(searchBody, `data-col="epic">ALP-10 Checkout Redesign<`) || !strings.Contains(searchBody, `data-sort-col="updated"`) || !strings.Contains(searchBody, `data-sort-value="2026-12-10T05:05:12.345Z"`) || !strings.Contains(searchBody, `<th>操作</th>`) {
		t.Fatalf("expected search table to display sortable Epic & Updated columns and non-sortable 操作, got:\n%s", searchBody)
	}

	// 3. Issue drawer shows Epic metadata and editable Epic select with project Epics
	req := httptest.NewRequest(http.MethodGet, "/issues/ALP-1", nil)
	req.Header.Set(drawerHeader, "1")
	req.AddCookie(sess)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	drawerHTML := readBody(t, resp)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(drawerHTML, `name="epic"`) || !strings.Contains(drawerHTML, "ALP-20 Payments V2") {
		t.Fatalf("expected drawer to render editable Epic select with project epics, got %d:\n%s", resp.StatusCode, drawerHTML)
	}

	// 4. Editing Epic in drawer sends parent={key: ALP-20} and updates both search row and board card in place
	editResp := postForm(t, app, "/issues/ALP-1/edit", url.Values{
		"site_id":    {"site-a"},
		"project_id": {"100"},
		"summary":    {"Checkout button"},
		"epic":       {"ALP-20"},
	}, sess)
	editBody := readBody(t, editResp)
	if editResp.StatusCode != 200 || !strings.Contains(editBody, `data-col="epic">ALP-20 Payments V2<`) {
		t.Fatalf("expected updated Epic in search row after drawer edit, got %d:\n%s", editResp.StatusCode, editBody)
	}
	parentMap, _ := updatedFields["parent"].(map[string]any)
	if parentMap["key"] != "ALP-20" {
		t.Fatalf("expected PUT parent={key:ALP-20}, got %#v", updatedFields)
	}
	updatedBoardBody := readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(updatedBoardBody, "ALP-20 Payments V2") {
		t.Fatalf("expected cached Sprint board card to reflect edited Epic in place, got:\n%s", updatedBoardBody)
	}
}

func TestIssueDrawerLinkedIssuesViewAddEditDelete(t *testing.T) {
	type mockLink struct {
		id, typeName, dir, targetKey, targetSummary string
	}
	links := []mockLink{
		{id: "L1", typeName: "Blocks", dir: "outward", targetKey: "ALP-2", targetSummary: "Initial target"},
	}
	nextID := 2
	var createdPayloads []map[string]any
	var deletedIDs []string

	renderLinksJSON := func() string {
		var parts []string
		for _, l := range links {
			inward, outward := "is blocked by", "blocks"
			if l.typeName == "Relates" {
				inward, outward = "relates to", "relates to"
			}
			fieldName := "outwardIssue"
			if l.dir == "inward" {
				fieldName = "inwardIssue"
			}
			parts = append(parts, fmt.Sprintf(
				`{"id":%q,"type":{"name":%q,"inward":%q,"outward":%q},%q:{"key":%q,"fields":{"summary":%q,"status":{"name":"In Progress"}}}}`,
				l.id, l.typeName, inward, outward, fieldName, l.targetKey, l.targetSummary,
			))
		}
		return "[" + strings.Join(parts, ",") + "]"
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case r.URL.Path == "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case r.URL.Path == "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-1" && r.Method == http.MethodGet:
			fmt.Fprintf(w, `{"key":"ALP-1","fields":{"summary":"Primary issue","status":{"name":"To Do"},"project":{"id":"100"},"issuelinks":%s}}`, renderLinksJSON())
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/search/jql":
			fmt.Fprint(w, `{"isLast":true,"issues":[{"key":"ALP-2","fields":{"assignee":{"displayName":"Bob"}}},{"key":"ALP-3","fields":{"assignee":null}},{"key":"ALP-4","fields":{"assignee":{"displayName":"Carol"}}}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-1/editmeta":
			fmt.Fprint(w, `{"fields":{"summary":{"name":"Summary","schema":{"type":"string","system":"summary"}}}}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-1/transitions":
			fmt.Fprint(w, `{"transitions":[]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issueLinkType":
			fmt.Fprint(w, `{"issueLinkTypes":[{"id":"1","name":"Blocks","inward":"is blocked by","outward":"blocks"},{"id":"2","name":"Relates","inward":"relates to","outward":"relates to"}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issueLink" && r.Method == http.MethodPost:
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			createdPayloads = append(createdPayloads, payload)
			typeMap, _ := payload["type"].(map[string]any)
			inMap, _ := payload["inwardIssue"].(map[string]any)
			outMap, _ := payload["outwardIssue"].(map[string]any)
			tName, _ := typeMap["name"].(string)
			inKey, _ := inMap["key"].(string)
			outKey, _ := outMap["key"].(string)
			dir, target := "outward", inKey
			if inKey == "ALP-1" {
				dir, target = "inward", outKey
			}
			links = append(links, mockLink{
				id:            fmt.Sprintf("L%d", nextID),
				typeName:      tName,
				dir:           dir,
				targetKey:     target,
				targetSummary: "Linked " + target,
			})
			nextID++
			w.WriteHeader(201)
		case strings.HasPrefix(r.URL.Path, "/ex/jira/site-a/rest/api/3/issueLink/") && r.Method == http.MethodDelete:
			id := strings.TrimPrefix(r.URL.Path, "/ex/jira/site-a/rest/api/3/issueLink/")
			deletedIDs = append(deletedIDs, id)
			links = slices.DeleteFunc(links, func(l mockLink) bool { return l.id == id })
			w.WriteHeader(204)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)

	// 1. Open drawer -> shows existing linked issue ALP-2 and link options
	req := httptest.NewRequest(http.MethodGet, "/issues/ALP-1", nil)
	req.Header.Set(drawerHeader, "1")
	req.AddCookie(sess)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, resp)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(body, "ALP-2") || !strings.Contains(body, "Initial target") || !strings.Contains(body, "Bob") || !strings.Contains(body, "is blocked by") || !strings.Contains(body, "relates to") {
		t.Fatalf("expected existing linked issue, assignee, and link options in drawer, got %d:\n%s", resp.StatusCode, body)
	}

	// 2. Add new inward link (ALP-1 is blocked by ALP-3)
	addReq := httptest.NewRequest(http.MethodPost, "/issues/ALP-1/links", strings.NewReader(url.Values{
		"site_id":    {"site-a"},
		"project_id": {"100"},
		"relation":   {"inward|Blocks"},
		"target_key": {"alp-3"},
	}.Encode()))
	addReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	addReq.Header.Set(drawerHeader, "1")
	addReq.AddCookie(sess)
	addResp, err := app.Test(addReq)
	if err != nil {
		t.Fatal(err)
	}
	addBody := readBody(t, addResp)
	addResp.Body.Close()
	if addResp.StatusCode != 200 || !strings.Contains(addBody, "ALP-3") || !strings.Contains(addBody, "Linked ALP-3") {
		t.Fatalf("expected ALP-3 added to drawer links, got %d:\n%s", addResp.StatusCode, addBody)
	}
	inMap, _ := createdPayloads[0]["inwardIssue"].(map[string]any)
	outMap, _ := createdPayloads[0]["outwardIssue"].(map[string]any)
	if inMap["key"] != "ALP-1" || outMap["key"] != "ALP-3" {
		t.Fatalf("expected inward link payload inward=ALP-1 outward=ALP-3, got %#v", createdPayloads[0])
	}

	// 3. Edit link L1 -> Relates ALP-4 (creates new link and deletes L1)
	editReq := httptest.NewRequest(http.MethodPost, "/issues/ALP-1/links/L1/edit", strings.NewReader(url.Values{
		"site_id":    {"site-a"},
		"project_id": {"100"},
		"relation":   {"outward|Relates"},
		"target_key": {"ALP-4"},
	}.Encode()))
	editReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	editReq.Header.Set(drawerHeader, "1")
	editReq.AddCookie(sess)
	editResp, err := app.Test(editReq)
	if err != nil {
		t.Fatal(err)
	}
	editBody := readBody(t, editResp)
	editResp.Body.Close()
	if editResp.StatusCode != 200 || !strings.Contains(editBody, "ALP-4") || strings.Contains(editBody, "Initial target") {
		t.Fatalf("expected L1 replaced by ALP-4, got %d:\n%s", editResp.StatusCode, editBody)
	}

	// 4. Delete link L2 (ALP-3)
	delReq := httptest.NewRequest(http.MethodPost, "/issues/ALP-1/links/L2/delete", strings.NewReader(url.Values{
		"site_id":    {"site-a"},
		"project_id": {"100"},
	}.Encode()))
	delReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	delReq.Header.Set(drawerHeader, "1")
	delReq.AddCookie(sess)
	delResp, err := app.Test(delReq)
	if err != nil {
		t.Fatal(err)
	}
	delBody := readBody(t, delResp)
	delResp.Body.Close()
	if delResp.StatusCode != 200 || strings.Contains(delBody, "ALP-3") || !strings.Contains(delBody, "ALP-4") {
		t.Fatalf("expected L2 deleted while ALP-4 remains, got %d:\n%s", delResp.StatusCode, delBody)
	}
	if len(deletedIDs) != 2 || deletedIDs[0] != "L1" || deletedIDs[1] != "L2" {
		t.Fatalf("expected deleted IDs [L1 L2], got %v", deletedIDs)
	}
}

func TestIssueDrawerLabelsAndCopyJiraLink(t *testing.T) {
	var lastPutLabels []any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case r.URL.Path == "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case r.URL.Path == "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[{"id":51,"name":"Sprint 51","state":"active"}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/agile/1.0/board/10/sprint/51/issue":
			fmt.Fprint(w, `{"total":1,"issues":[{"key":"ALP-1","fields":{"summary":"Board card","status":{"id":"1","name":"To Do"},"assignee":{"accountId":"acc-alice","displayName":"Alice"},"project":{"id":"100"}}}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/filter/my":
			fmt.Fprint(w, `[]`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/user/assignable/search":
			fmt.Fprint(w, `[{"accountId":"acc-alice","displayName":"Alice"}]`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/search/jql":
			fmt.Fprint(w, `{"isLast":true,"issues":[{"key":"ALP-1","fields":{"summary":"Board card","status":{"name":"To Do"},"assignee":{"accountId":"acc-alice","displayName":"Alice"},"project":{"id":"100"}}}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-1" && r.Method == http.MethodGet:
			fmt.Fprint(w, `{"key":"ALP-1","fields":{"summary":"Board card","status":{"name":"To Do"},"project":{"id":"100"},"labels":["backend"]}}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-1/editmeta":
			fmt.Fprint(w, `{"fields":{"labels":{"name":"Labels","schema":{"type":"array","system":"labels"}}}}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-1/transitions":
			fmt.Fprint(w, `{"transitions":[]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/jql/autocompletedata/suggestions":
			fmt.Fprint(w, `{"results":[{"value":"frontend"},{"value":"framework"}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-1" && r.Method == http.MethodPut:
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			fields, _ := payload["fields"].(map[string]any)
			lastPutLabels, _ = fields["labels"].([]any)
			w.WriteHeader(204)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)

	// 1. Copy Jira link and copy Assignee ID buttons appear on Sprint board and Search table
	boardHTML := readBody(t, visit(t, app, "/", sess))
	wantCopy := `class="copy-jira-link" data-copy-url="https://alpha.atlassian.net/browse/ALP-1"`
	wantCopyAssignee := `class="copy-jira-link" data-copy-url="acc-alice" data-copy-title="複製負責人 ID"`
	if !strings.Contains(boardHTML, wantCopy) || !strings.Contains(boardHTML, wantCopyAssignee) {
		t.Fatalf("expected copy Jira link and assignee ID buttons on board card, got:\n%s", boardHTML)
	}
	postForm(t, app, "/search", url.Values{"mode": {"jql"}, "jql": {"status = \"To Do\""}}, sess)
	searchHTML := readBody(t, visit(t, app, "/search", sess))
	if !strings.Contains(searchHTML, wantCopy) || !strings.Contains(searchHTML, wantCopyAssignee) || !strings.Contains(searchHTML, `id="jql-assignee-insert"`) || !strings.Contains(searchHTML, `value='assignee = "acc-alice"'`) {
		t.Fatalf("expected copy Jira link, assignee ID button, and JQL assignee insert helper on search page, got:\n%s", searchHTML)
	}

	// 2. Open drawer -> shows existing label, copy link button, and label autocomplete input
	req := httptest.NewRequest(http.MethodGet, "/issues/ALP-1", nil)
	req.Header.Set(drawerHeader, "1")
	req.AddCookie(sess)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	drawerHTML := readBody(t, resp)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(drawerHTML, "backend") || !strings.Contains(drawerHTML, "data-label-search") || !strings.Contains(drawerHTML, wantCopy) {
		t.Fatalf("expected drawer labels, autocomplete input, and copy link button, got %d:\n%s", resp.StatusCode, drawerHTML)
	}

	// 3. Label text search endpoint returns Jira suggestions
	sugBody := readBody(t, visit(t, app, "/api/labels?q=fr", sess))
	if !strings.Contains(sugBody, `"frontend"`) || !strings.Contains(sugBody, `"framework"`) {
		t.Fatalf("expected label suggestions from /api/labels, got %s", sugBody)
	}

	// 4. Reject label with space (400), then Add / Edit / Delete label
	badResp := postForm(t, app, "/issues/ALP-1/labels", url.Values{"site_id": {"site-a"}, "project_id": {"100"}, "label": {"has space"}}, sess)
	if badResp.StatusCode != 400 {
		t.Fatalf("expected 400 for label containing space, got %d", badResp.StatusCode)
	}

	postDrawer := func(path string, vals url.Values) (int, string) {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(vals.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set(drawerHeader, "1")
		r.AddCookie(sess)
		res, err := app.Test(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		return res.StatusCode, readBody(t, res)
	}

	st, html := postDrawer("/issues/ALP-1/labels", url.Values{"site_id": {"site-a"}, "project_id": {"100"}, "label": {"urgent"}})
	if st != 200 || !strings.Contains(html, "urgent") || len(lastPutLabels) != 2 {
		t.Fatalf("expected urgent added, status=%d labels=%v", st, lastPutLabels)
	}

	st, html = postDrawer("/issues/ALP-1/labels/edit", url.Values{"site_id": {"site-a"}, "project_id": {"100"}, "old_label": {"backend"}, "new_label": {"api"}})
	if st != 200 || !strings.Contains(html, "api") || strings.Contains(html, `data-edit-label="backend"`) {
		t.Fatalf("expected backend renamed to api, status=%d labels=%v", st, lastPutLabels)
	}

	st, html = postDrawer("/issues/ALP-1/labels/delete", url.Values{"site_id": {"site-a"}, "project_id": {"100"}, "label": {"urgent"}})
	if st != 200 || strings.Contains(html, `data-edit-label="urgent"`) || !strings.Contains(html, "api") {
		t.Fatalf("expected urgent deleted while api remains, status=%d labels=%v", st, lastPutLabels)
	}
}

func TestStandaloneIssuePageSupportsConcurrentMultiTabEditing(t *testing.T) {
	putByKey := make(map[string]map[string]any)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case r.URL.Path == "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case r.URL.Path == "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-1" && r.Method == http.MethodGet:
			fmt.Fprint(w, `{"key":"ALP-1","fields":{"summary":"First issue","status":{"name":"To Do"},"project":{"id":"100"}}}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-2" && r.Method == http.MethodGet:
			fmt.Fprint(w, `{"key":"ALP-2","fields":{"summary":"Second issue","status":{"name":"In Progress"},"project":{"id":"100"},"issuelinks":[{"id":"L1","type":{"name":"Relates","inward":"relates to","outward":"relates to"},"outwardIssue":{"key":"ALP-1","fields":{"summary":"First issue","status":{"name":"To Do"}}}}]}}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-1/editmeta",
			r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-2/editmeta":
			fmt.Fprint(w, `{"fields":{"summary":{"name":"Summary","schema":{"type":"string","system":"summary"}}}}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-1/transitions",
			r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-2/transitions":
			fmt.Fprint(w, `{"transitions":[]}`)
		case (r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-1" || r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-2") && r.Method == http.MethodPut:
			k := strings.TrimPrefix(r.URL.Path, "/ex/jira/site-a/rest/api/3/issue/")
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			fields, _ := payload["fields"].(map[string]any)
			putByKey[k] = fields
			w.WriteHeader(204)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)

	// 1. Open ALP-1 in main drawer -> shows pop-out link to /issues/ALP-1?standalone=1
	req1 := httptest.NewRequest(http.MethodGet, "/issues/ALP-1", nil)
	req1.Header.Set(drawerHeader, "1")
	req1.AddCookie(sess)
	resp1, err := app.Test(req1)
	if err != nil {
		t.Fatal(err)
	}
	drawer1 := readBody(t, resp1)
	resp1.Body.Close()
	if resp1.StatusCode != 200 || !strings.Contains(drawer1, `href="/issues/ALP-1?standalone=1" target="_blank"`) {
		t.Fatalf("expected pop-out standalone link in drawer, got %d:\n%s", resp1.StatusCode, drawer1)
	}

	// 2. Open ALP-2 in standalone tab -> renders full standalone page with linked issue opening in new standalone tab
	standaloneBody := readBody(t, visit(t, app, "/issues/ALP-2?standalone=1", sess))
	if !strings.Contains(standaloneBody, "<title>ALP-2 · Mini Jira</title>") || !strings.Contains(standaloneBody, "返回工作台") || !strings.Contains(standaloneBody, `href="/issues/ALP-1?standalone=1" target="_blank"`) {
		t.Fatalf("expected standalone page for ALP-2, got:\n%s", standaloneBody)
	}

	// 3. Edit ALP-2 from standalone tab -> updates ALP-2 without clobbering ALP-1 in main workspace drawer
	editReq := httptest.NewRequest(http.MethodPost, "/issues/ALP-2/edit", strings.NewReader(url.Values{
		"site_id":    {"site-a"},
		"project_id": {"100"},
		"summary":    {"Second issue updated"},
	}.Encode()))
	editReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	editReq.Header.Set(drawerHeader, "1")
	editReq.Header.Set(standaloneHeader, "1")
	editReq.AddCookie(sess)
	editResp, err := app.Test(editReq)
	if err != nil {
		t.Fatal(err)
	}
	editBody := readBody(t, editResp)
	editResp.Body.Close()
	if editResp.StatusCode != 200 || putByKey["ALP-2"]["summary"] != "Second issue updated" || !strings.Contains(editBody, "返回工作台") {
		t.Fatalf("expected standalone edit of ALP-2 to succeed and preserve standalone header, status=%d fields=%#v", editResp.StatusCode, putByKey)
	}
	mainPage := readBody(t, visit(t, app, "/", sess))
	if !strings.Contains(mainPage, `data-issue-key="ALP-1"`) {
		t.Fatalf("standalone tab edit must not clobber ALP-1 in main workspace drawer")
	}
}

func TestIssueDrawerExpandSprintsAndClearAllSprints(t *testing.T) {
	var clearedPayload map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case r.URL.Path == "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case r.URL.Path == "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[{"id":51,"name":"Sprint 51","state":"active"}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/agile/1.0/board/10/sprint/51/issue":
			fmt.Fprint(w, `{"total":0,"issues":[]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-1" && r.Method == http.MethodGet:
			fmt.Fprint(w, `{"key":"ALP-1","fields":{"summary":"Multi sprint issue","status":{"name":"To Do"},"project":{"id":"100"},"customfield_10020":[{"id":49,"name":"Sprint 49","state":"closed"},{"id":51,"name":"Sprint 51","state":"active"}]}}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-1/editmeta":
			fmt.Fprint(w, `{"fields":{"summary":{"name":"Summary","schema":{"type":"string","system":"summary"}}}}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-1/transitions":
			fmt.Fprint(w, `{"transitions":[]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-1" && r.Method == http.MethodPut:
			_ = json.NewDecoder(r.Body).Decode(&clearedPayload)
			w.WriteHeader(204)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)

	// 1. Open drawer -> shows expandable list with both Sprint 49 (已結束) and Sprint 51 (進行中) + clear button
	req := httptest.NewRequest(http.MethodGet, "/issues/ALP-1", nil)
	req.Header.Set(drawerHeader, "1")
	req.AddCookie(sess)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	drawerHTML := readBody(t, resp)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(drawerHTML, "共 2 個") || !strings.Contains(drawerHTML, "Sprint 49") || !strings.Contains(drawerHTML, "已結束") || !strings.Contains(drawerHTML, "Sprint 51") || !strings.Contains(drawerHTML, "進行中") || !strings.Contains(drawerHTML, "移出進行中／未來 Sprint") {
		t.Fatalf("expected expandable sprints list and clear button, got %d:\n%s", resp.StatusCode, drawerHTML)
	}
	if listStart := strings.Index(drawerHTML, `class="drawer-sprint-list"`); listStart < 0 || strings.Index(drawerHTML[listStart:], "Sprint 51") > strings.Index(drawerHTML[listStart:], "Sprint 49") {
		t.Fatalf("expected sprints sorted newest-to-oldest (Sprint 51 before Sprint 49), got:\n%s", drawerHTML)
	}

	// 2. Clear active/future Sprints -> sends customfield_10020=null, removes Sprint 51, honestly keeps closed Sprint 49
	clrReq := httptest.NewRequest(http.MethodPost, "/issues/ALP-1/sprint/clear", strings.NewReader(url.Values{
		"site_id":    {"site-a"},
		"project_id": {"100"},
	}.Encode()))
	clrReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	clrReq.Header.Set(drawerHeader, "1")
	clrReq.AddCookie(sess)
	clrResp, err := app.Test(clrReq)
	if err != nil {
		t.Fatal(err)
	}
	clrHTML := readBody(t, clrResp)
	clrResp.Body.Close()
	fields, _ := clearedPayload["fields"].(map[string]any)
	val, hasKey := fields["customfield_10020"]
	if clrResp.StatusCode != 200 || !hasKey || val != nil || !strings.Contains(clrHTML, "已結束的歷史 Sprint 由 Jira 保留無法移除") || !strings.Contains(clrHTML, "Sprint 49") || strings.Contains(clrHTML, "Sprint 51") || strings.Contains(clrHTML, `action="/issues/ALP-1/sprint/clear"`) {
		t.Fatalf("expected active sprint cleared and closed sprint preserved, status=%d payload=%#v html:\n%s", clrResp.StatusCode, clearedPayload, clrHTML)
	}
}

func TestIssueTypeIconsAcrossBoardSearchAndDrawer(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case r.URL.Path == "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case r.URL.Path == "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[{"id":51,"name":"Sprint 51","state":"active"}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/agile/1.0/board/10/sprint/51/issue":
			fmt.Fprint(w, `{"total":3,"issues":[
				{"key":"ALP-1","fields":{"summary":"Fix crash","issuetype":{"name":"Bug","hierarchyLevel":0},"status":{"id":"1","name":"To Do"},"project":{"id":"100"}}},
				{"key":"ALP-2","fields":{"summary":"User checkout","issuetype":{"name":"Story","hierarchyLevel":0},"status":{"id":"1","name":"To Do"},"project":{"id":"100"}}},
				{"key":"ALP-3","fields":{"summary":"Faster cache","issuetype":{"name":"Improvement","hierarchyLevel":0},"status":{"id":"1","name":"To Do"},"project":{"id":"100"}}}
			]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/filter/my":
			fmt.Fprint(w, `[]`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/search/jql":
			fmt.Fprint(w, `{"isLast":true,"issues":[
				{"key":"ALP-10","fields":{"summary":"Platform Epic","issuetype":{"name":"Epic"},"status":{"name":"In Progress"},"project":{"id":"100"}}},
				{"key":"ALP-11","fields":{"summary":"Routine task","issuetype":{"name":"Task"},"status":{"name":"To Do"},"project":{"id":"100"}}},
				{"key":"ALP-12","fields":{"summary":"Custom spike","issuetype":{"name":"Spike"},"status":{"name":"To Do"},"project":{"id":"100"}}}
			]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-1" && r.Method == http.MethodGet:
			fmt.Fprint(w, `{"key":"ALP-1","fields":{"summary":"Fix crash","issuetype":{"name":"Bug"},"status":{"name":"To Do"},"project":{"id":"100"}}}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-1/editmeta":
			fmt.Fprint(w, `{"fields":{"summary":{"name":"Summary","schema":{"type":"string","system":"summary"}}}}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-1/transitions":
			fmt.Fprint(w, `{"transitions":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)

	// Sprint board shows bug, story, improvement icons
	boardHTML := readBody(t, visit(t, app, "/", sess))
	for _, want := range []string{`data-issue-type="bug"`, `data-issue-type="story"`, `data-issue-type="improvement"`} {
		if !strings.Contains(boardHTML, want) {
			t.Fatalf("expected %s on Sprint board, got:\n%s", want, boardHTML)
		}
	}

	// Search results show epic, task, other icons
	postForm(t, app, "/search", url.Values{"mode": {"jql"}, "jql": {"project = 100"}}, sess)
	searchHTML := readBody(t, visit(t, app, "/search", sess))
	for _, want := range []string{`data-issue-type="epic"`, `data-issue-type="task"`, `data-issue-type="other"`} {
		if !strings.Contains(searchHTML, want) {
			t.Fatalf("expected %s in search results, got:\n%s", want, searchHTML)
		}
	}

	// Issue drawer shows bug icon next to title
	req := httptest.NewRequest(http.MethodGet, "/issues/ALP-1", nil)
	req.Header.Set(drawerHeader, "1")
	req.AddCookie(sess)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	drawerHTML := readBody(t, resp)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(drawerHTML, `data-issue-type="bug"`) {
		t.Fatalf("expected bug icon in issue drawer title, got %d:\n%s", resp.StatusCode, drawerHTML)
	}
}

func TestEpicIssueDisplaysChildIssuesSeparatelyFromLinkedIssues(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case r.URL.Path == "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case r.URL.Path == "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			fmt.Fprint(w, `{"isLast":true,"values":[]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-10" && r.Method == http.MethodGet:
			fmt.Fprint(w, `{"key":"ALP-10","fields":{"summary":"Checkout Epic","issuetype":{"name":"Epic","hierarchyLevel":1},"status":{"name":"In Progress"},"project":{"id":"100"},"issuelinks":[]}}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-10/editmeta":
			fmt.Fprint(w, `{"fields":{"summary":{"name":"Summary","schema":{"type":"string","system":"summary"}}}}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/issue/ALP-10/transitions":
			fmt.Fprint(w, `{"transitions":[]}`)
		case r.URL.Path == "/ex/jira/site-a/rest/api/3/search/jql":
			var req struct {
				JQL string `json:"jql"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if strings.Contains(req.JQL, `parent = "ALP-10"`) {
				fmt.Fprint(w, `{"isLast":true,"issues":[
					{"key":"ALP-11","fields":{"summary":"Build cart UI","issuetype":{"name":"Story"},"status":{"name":"In Progress"},"assignee":{"displayName":"Alice"},"updated":"2026-12-10T05:05:12.000+0000"}},
					{"key":"ALP-12","fields":{"summary":"Fix tax rounding","issuetype":{"name":"Bug"},"status":{"name":"To Do"},"assignee":null,"updated":"2026-12-09T10:00:00.000+0000"}}
				]}`)
				return
			}
			fmt.Fprint(w, `{"isLast":true,"issues":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)

	// Drawer view for Epic shows dedicated Epic children section separate from Linked Issues
	req := httptest.NewRequest(http.MethodGet, "/issues/ALP-10", nil)
	req.Header.Set(drawerHeader, "1")
	req.AddCookie(sess)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	drawerHTML := readBody(t, resp)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(drawerHTML, "Epic 內的所有票券（2）") || !strings.Contains(drawerHTML, `data-epic-child-key="ALP-11"`) || !strings.Contains(drawerHTML, "Build cart UI") || !strings.Contains(drawerHTML, "狀態：In Progress") || !strings.Contains(drawerHTML, "更新：2026-12-") || !strings.Contains(drawerHTML, "Alice") || !strings.Contains(drawerHTML, `data-epic-child-key="ALP-12"`) || !strings.Contains(drawerHTML, "未指派") || !strings.Contains(drawerHTML, "目前沒有關聯票券") {
		t.Fatalf("expected dedicated Epic children section with status & updated date, got %d:\n%s", resp.StatusCode, drawerHTML)
	}

	// Standalone Epic page opens child issues in new standalone tabs
	standaloneHTML := readBody(t, visit(t, app, "/issues/ALP-10?standalone=1", sess))
	if !strings.Contains(standaloneHTML, "Epic 內的所有票券（2）") || !strings.Contains(standaloneHTML, `href="/issues/ALP-11?standalone=1" target="_blank"`) {
		t.Fatalf("expected standalone Epic page to list child issues with standalone tab links, got:\n%s", standaloneHTML)
	}
}

func TestBoardAsyncShellAndPartialReload(t *testing.T) {
	sprintCalls := 0
	cardSummary := "Initial card"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"tok-1","expires_in":3600}`)
		case "/me":
			fmt.Fprint(w, `{"account_id":"acct-1"}`)
		case "/oauth/token/accessible-resources":
			fmt.Fprint(w, `[{"id":"site-a","name":"Alpha Site","url":"https://alpha.atlassian.net","scopes":["read:jira-work","write:jira-work"]}]`)
		case "/ex/jira/site-a/rest/api/3/project/search":
			fmt.Fprint(w, `{"values":[{"id":"100","key":"ALP","name":"Alpha Project"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board":
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint":
			sprintCalls++
			fmt.Fprint(w, `{"isLast":true,"values":[{"id":51,"name":"Sprint 51","state":"active"}]}`)
		case "/ex/jira/site-a/rest/agile/1.0/board/10/sprint/51/issue":
			fmt.Fprintf(w, `{"total":1,"issues":[{"key":"ALP-1","fields":{"summary":%q,"status":{"id":"1","name":"To Do"},"project":{"id":"100"}}}]}`, cardSummary)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	app := newScopeTestApp(upstream, t.TempDir())
	sess := signIn(t, app, "granted")
	postForm(t, app, "/scope/site", url.Values{"site_id": {"site-a"}}, sess)
	postForm(t, app, "/scope/project", url.Values{"project_id": {"100"}}, sess)
	postForm(t, app, "/scope/board", url.Values{"board_id": {"10"}}, sess)

	// 1. Browser visit (Accept: text/html) before cache returns instant shell with 0 Jira sprint calls
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	req.AddCookie(sess)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	shellHTML := readBody(t, resp)
	resp.Body.Close()
	if resp.StatusCode != 200 || sprintCalls != 0 || !strings.Contains(shellHTML, `data-board-async="/board/content"`) || !strings.Contains(shellHTML, "載入 Sprint 看板中") {
		t.Fatalf("expected instant async board shell with 0 sprint calls, got status=%d calls=%d:\n%s", resp.StatusCode, sprintCalls, shellHTML)
	}

	// 2. Async GET /board/content loads Sprint board and returns partial without outer <html>
	partHTML := readBody(t, visit(t, app, "/board/content", sess))
	if sprintCalls != 1 || !strings.Contains(partHTML, "Initial card") || strings.Contains(partHTML, "<html") {
		t.Fatalf("expected board_content partial with Initial card, calls=%d:\n%s", sprintCalls, partHTML)
	}

	// 3. Subsequent browser visit renders cached board immediately without loading shell
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.Header.Set("Accept", "text/html")
	req2.AddCookie(sess)
	resp2, err := app.Test(req2)
	if err != nil {
		t.Fatal(err)
	}
	cachedHTML := readBody(t, resp2)
	resp2.Body.Close()
	if sprintCalls != 1 || strings.Contains(cachedHTML, `data-board-async=`) || !strings.Contains(cachedHTML, "Initial card") {
		t.Fatalf("expected cached board directly on revisit, calls=%d:\n%s", sprintCalls, cachedHTML)
	}

	// 4. Partial POST /board/reload refreshes from Jira and returns updated partial
	cardSummary = "Refreshed card"
	relReq := httptest.NewRequest(http.MethodPost, "/board/reload", nil)
	relReq.Header.Set(boardHeader, "1")
	relReq.AddCookie(sess)
	relResp, err := app.Test(relReq)
	if err != nil {
		t.Fatal(err)
	}
	relHTML := readBody(t, relResp)
	relResp.Body.Close()
	if relResp.StatusCode != 200 || sprintCalls != 2 || !strings.Contains(relHTML, "Refreshed card") || strings.Contains(relHTML, "<html") {
		t.Fatalf("expected partial reload with Refreshed card, status=%d calls=%d:\n%s", relResp.StatusCode, sprintCalls, relHTML)
	}
}
