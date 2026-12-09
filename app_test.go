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
			if r.URL.Query().Get("projectKeyOrId") != "100" || r.URL.Query().Get("type") != "scrum" {
				http.Error(w, "unexpected board query", 400)
				return
			}
			fmt.Fprint(w, `{"values":[{"id":10,"name":"Alpha Scrum","type":"scrum"},{"id":11,"name":"Alpha Kanban","type":"kanban"}]}`)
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
	if !strings.Contains(body, "Alpha Site") || !strings.Contains(body, "Alpha Project") || !strings.Contains(body, "Alpha Scrum") || !strings.Contains(body, "尚未選擇 Board") {
		t.Fatalf("expected project selected without board + scrum selector, got:\n%s", body)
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
