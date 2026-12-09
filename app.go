package main

import (
	"context"
	"crypto/rand"
	"embed"
	"io/fs"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/template/html/v3"
)

//go:embed views
var pages embed.FS

const port = "3000"
const baseURL = "http://localhost:" + port
const callbackPath = "/oauth/callback"
const callbackURL = baseURL + callbackPath
const sessionCookie = "mini_jira_session"

type scope struct {
	siteID    string
	projects  []project
	projectID string
	boards    []board
	boardID   int
}

type session struct {
	state     string
	accountID string
	token     string
	sites     []site
	scope     scope
	expires   time.Time
}

type sessions struct {
	sync.Mutex
	entries map[string]session
}

func (e session) expired(now time.Time) bool {
	return !e.expires.After(now)
}

func findSite(sites []site, id string) *site {
	for i := range sites {
		if sites[i].ID == id {
			return &sites[i]
		}
	}
	return nil
}

func findProject(projects []project, id string) *project {
	for i := range projects {
		if projects[i].ID == id {
			return &projects[i]
		}
	}
	return nil
}

func findBoard(boards []board, id int) *board {
	for i := range boards {
		if boards[i].ID == id {
			return &boards[i]
		}
	}
	return nil
}

func (e session) currentSite() *site       { return findSite(e.sites, e.scope.siteID) }
func (e session) currentProject() *project { return findProject(e.scope.projects, e.scope.projectID) }
func (e session) currentBoard() *board     { return findBoard(e.scope.boards, e.scope.boardID) }

func (s *sessions) issue(c fiber.Ctx, entry session, name, path string) {
	key := rand.Text()
	s.Lock()
	now := time.Now()
	for k, v := range s.entries {
		if v.expired(now) {
			delete(s.entries, k)
		}
	}
	s.entries[key] = entry
	s.Unlock()
	c.Cookie(&fiber.Cookie{Name: name, Value: key, HTTPOnly: true, SameSite: "Lax", Path: path, Expires: entry.expires})
}

func (s *sessions) current(key string) session {
	s.Lock()
	defer s.Unlock()
	e := s.entries[key]
	if e.expired(time.Now()) {
		delete(s.entries, key)
		return session{}
	}
	return e
}

func (s *sessions) update(key string, fn func(*session)) bool {
	s.Lock()
	defer s.Unlock()
	e, ok := s.entries[key]
	if !ok || e.expired(time.Now()) {
		delete(s.entries, key)
		return false
	}
	fn(&e)
	s.entries[key] = e
	return true
}

func (s *sessions) consume(key, state string) bool {
	s.Lock()
	defer s.Unlock()
	e, ok := s.entries[key]
	if !ok || state == "" || e.state != state || e.expired(time.Now()) {
		return false
	}
	delete(s.entries, key)
	return true
}

func homeData(entry session, message string) fiber.Map {
	return fiber.Map{
		"Message":        message,
		"SignedIn":       entry.token != "",
		"Sites":          entry.sites,
		"CurrentSite":    entry.currentSite(),
		"Projects":       entry.scope.projects,
		"CurrentProject": entry.currentProject(),
		"Boards":         entry.scope.boards,
		"CurrentBoard":   entry.currentBoard(),
	}
}

func restoreProjectScope(ctx context.Context, p provider, prefs *prefStore, accountID, token, siteID, projectID string) ([]board, int, error) {
	boards, err := p.boards(ctx, token, siteID, projectID)
	if err != nil {
		return nil, 0, err
	}
	saved, err := prefs.load(accountID)
	if err != nil {
		return boards, 0, nil
	}
	boardID := saved.Sites[siteID].Boards[projectID]
	if findBoard(boards, boardID) == nil {
		boardID = 0
	}
	return boards, boardID, nil
}

func restoreSiteScope(ctx context.Context, p provider, prefs *prefStore, accountID, token, siteID string) (scope, error, error) {
	projects, err := p.projects(ctx, token, siteID)
	if err != nil {
		return scope{}, nil, err
	}
	sc := scope{siteID: siteID, projects: projects}
	saved, err := prefs.load(accountID)
	if err != nil {
		return sc, nil, nil
	}
	sp := saved.Sites[siteID]
	if sp.LastProjectID == "" || findProject(projects, sp.LastProjectID) == nil {
		return sc, nil, nil
	}
	sc.projectID = sp.LastProjectID
	boards, boardID, boardErr := restoreProjectScope(ctx, p, prefs, accountID, token, siteID, sc.projectID)
	if boardErr != nil {
		return sc, boardErr, nil
	}
	sc.boards = boards
	sc.boardID = boardID
	return sc, nil, nil
}

func newApp(p provider, dataDir string) *fiber.App {
	views, err := fs.Sub(pages, "views")
	if err != nil {
		panic(err)
	}
	app := fiber.New(fiber.Config{
		Views:     html.NewFileSystem(http.FS(views), ".html"),
		Immutable: true,
	})
	store := sessions{entries: make(map[string]session)}
	prefs := &prefStore{dataDir: dataDir}
	app.Use(func(c fiber.Ctx) error {
		c.Set("Cache-Control", "no-store")
		c.Set("Referrer-Policy", "no-referrer")
		return c.Next()
	})
	app.Get("/", func(c fiber.Ctx) error {
		entry := store.current(c.Cookies(sessionCookie))
		return c.Render("home", homeData(entry, ""))
	})
	app.Post("/scope/site", func(c fiber.Ctx) error {
		key := c.Cookies(sessionCookie)
		entry := store.current(key)
		if entry.token == "" {
			return c.Redirect().To("/")
		}
		siteID := c.FormValue("site_id")
		if findSite(entry.sites, siteID) == nil {
			return c.Status(400).Render("home", homeData(entry, "無效的站台選擇。"))
		}
		sc, boardErr, err := restoreSiteScope(c.Context(), p, prefs, entry.accountID, entry.token, siteID)
		if err != nil {
			return c.Status(502).Render("home", homeData(entry, "無法取得該站台的專案清單。"))
		}
		if err := prefs.saveSite(entry.accountID, siteID); err != nil {
			return c.Status(500).Render("home", homeData(entry, "無法保存站台偏好。"))
		}
		store.update(key, func(e *session) {
			e.scope = sc
		})
		if boardErr != nil {
			return c.Status(502).Render("home", homeData(store.current(key), "無法取得該專案的 Scrum Board 清單。"))
		}
		return c.Redirect().To("/")
	})
	app.Post("/scope/project", func(c fiber.Ctx) error {
		key := c.Cookies(sessionCookie)
		entry := store.current(key)
		if entry.token == "" {
			return c.Redirect().To("/")
		}
		if entry.currentSite() == nil {
			return c.Status(400).Render("home", homeData(entry, "請先選擇站台。"))
		}
		projectID := c.FormValue("project_id")
		if findProject(entry.scope.projects, projectID) == nil {
			return c.Status(400).Render("home", homeData(entry, "無效的專案選擇。"))
		}
		boards, boardID, err := restoreProjectScope(c.Context(), p, prefs, entry.accountID, entry.token, entry.scope.siteID, projectID)
		if err != nil {
			return c.Status(502).Render("home", homeData(entry, "無法取得該專案的 Scrum Board 清單。"))
		}
		if err := prefs.saveProject(entry.accountID, entry.scope.siteID, projectID); err != nil {
			return c.Status(500).Render("home", homeData(entry, "無法保存專案偏好。"))
		}
		store.update(key, func(e *session) {
			e.scope.projectID = projectID
			e.scope.boards = boards
			e.scope.boardID = boardID
		})
		return c.Redirect().To("/")
	})
	app.Post("/scope/board", func(c fiber.Ctx) error {
		key := c.Cookies(sessionCookie)
		entry := store.current(key)
		if entry.token == "" {
			return c.Redirect().To("/")
		}
		if entry.currentProject() == nil {
			return c.Status(400).Render("home", homeData(entry, "請先選擇專案。"))
		}
		boardID, err := strconv.Atoi(c.FormValue("board_id"))
		if err != nil || boardID <= 0 || findBoard(entry.scope.boards, boardID) == nil {
			return c.Status(400).Render("home", homeData(entry, "無效的 Board 選擇。"))
		}
		if err := prefs.saveBoard(entry.accountID, entry.scope.siteID, entry.scope.projectID, boardID); err != nil {
			return c.Status(500).Render("home", homeData(entry, "無法保存 Board 偏好。"))
		}
		store.update(key, func(e *session) {
			e.scope.boardID = boardID
		})
		return c.Redirect().To("/")
	})
	app.Get("/login", func(c fiber.Ctx) error {
		state := rand.Text()
		store.issue(c, session{state: state, expires: time.Now().Add(10 * time.Minute)}, "jira_login_"+state, callbackPath)
		q := url.Values{
			"audience": {"api.atlassian.com"}, "scope": {oauthScope}, "prompt": {"consent"},
			"client_id": {p.clientID}, "redirect_uri": {callbackURL}, "state": {state}, "response_type": {"code"},
		}
		return c.Redirect().To("https://auth.atlassian.com/authorize?" + q.Encode())
	})
	app.Get(callbackPath, func(c fiber.Ctx) error {
		state := c.Query("state")
		attemptCookie := "jira_login_" + state
		if !store.consume(c.Cookies(attemptCookie), state) {
			return c.Status(400).Render("home", fiber.Map{"Message": "登入請求無效或已過期，請重新登入。"})
		}
		c.Cookie(&fiber.Cookie{Name: attemptCookie, Path: callbackPath, HTTPOnly: true, SameSite: "Lax", Expires: time.Unix(1, 0)})
		if c.Query("error") != "" {
			return c.Redirect().To("/")
		}
		if c.Query("code") == "" {
			return c.Status(400).Render("home", fiber.Map{"Message": "缺少授權碼，請重新登入。"})
		}
		signedIn, err := p.authorize(c.Context(), c.Query("code"))
		if err != nil {
			return c.Status(502).Render("home", fiber.Map{"Message": "無法取得 Jira 授權或站台清單，請重新登入。"})
		}
		if saved, err := prefs.load(signedIn.accountID); err == nil && saved.LastSiteID != "" && findSite(signedIn.sites, saved.LastSiteID) != nil {
			if sc, _, err := restoreSiteScope(c.Context(), p, prefs, signedIn.accountID, signedIn.token, saved.LastSiteID); err == nil {
				signedIn.scope = sc
			}
		}
		store.issue(c, signedIn, sessionCookie, "/")
		return c.Redirect().To("/")
	})
	return app
}
