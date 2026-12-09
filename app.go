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

type session struct {
	state     string
	accountID string
	token     string
	sites     []site
	siteID    string
	projects  []project
	projectID string
	boards    []board
	boardID   int
	expires   time.Time
}

type sessions struct {
	sync.Mutex
	entries map[string]session
}

func (e session) expired(now time.Time) bool {
	return !e.expires.After(now)
}

func (e session) currentSite() *site {
	for i := range e.sites {
		if e.sites[i].ID == e.siteID {
			return &e.sites[i]
		}
	}
	return nil
}

func (e session) currentProject() *project {
	for i := range e.projects {
		if e.projects[i].ID == e.projectID {
			return &e.projects[i]
		}
	}
	return nil
}

func (e session) currentBoard() *board {
	for i := range e.boards {
		if e.boards[i].ID == e.boardID {
			return &e.boards[i]
		}
	}
	return nil
}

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
		"Projects":       entry.projects,
		"CurrentProject": entry.currentProject(),
		"Boards":         entry.boards,
		"CurrentBoard":   entry.currentBoard(),
	}
}

func hasProject(projects []project, id string) bool {
	for _, proj := range projects {
		if proj.ID == id {
			return true
		}
	}
	return false
}

func hasBoard(boards []board, id int) bool {
	for _, b := range boards {
		if b.ID == id {
			return true
		}
	}
	return false
}

func restoreSiteScope(ctx context.Context, p provider, prefs *prefStore, accountID, token, siteID string) ([]project, string, []board, int, error) {
	projects, err := p.projects(ctx, token, siteID)
	if err != nil {
		return nil, "", nil, 0, err
	}
	saved, err := prefs.load(accountID)
	if err != nil {
		return projects, "", nil, 0, nil
	}
	sp := saved.Sites[siteID]
	if sp.LastProjectID == "" || !hasProject(projects, sp.LastProjectID) {
		return projects, "", nil, 0, nil
	}
	boards, err := p.boards(ctx, token, siteID, sp.LastProjectID)
	if err != nil {
		return projects, sp.LastProjectID, nil, 0, nil
	}
	boardID := sp.Boards[sp.LastProjectID]
	if !hasBoard(boards, boardID) {
		boardID = 0
	}
	return projects, sp.LastProjectID, boards, boardID, nil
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
	if !hasBoard(boards, boardID) {
		boardID = 0
	}
	return boards, boardID, nil
}

func newApp(p provider) *fiber.App {
	views, err := fs.Sub(pages, "views")
	if err != nil {
		panic(err)
	}
	app := fiber.New(fiber.Config{
		Views:     html.NewFileSystem(http.FS(views), ".html"),
		Immutable: true,
	})
	store := sessions{entries: make(map[string]session)}
	prefs := &prefStore{dataDir: p.dataDir}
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
		var selected *site
		for i := range entry.sites {
			if entry.sites[i].ID == siteID {
				selected = &entry.sites[i]
				break
			}
		}
		if selected == nil {
			return c.Status(400).Render("home", homeData(entry, "無效的站台選擇。"))
		}
		projects, projectID, boards, boardID, err := restoreSiteScope(c.Context(), p, prefs, entry.accountID, entry.token, siteID)
		if err != nil {
			return c.Status(502).Render("home", homeData(entry, "無法取得該站台的專案清單。"))
		}
		if err := prefs.saveSite(entry.accountID, siteID); err != nil {
			return c.Status(500).Render("home", homeData(entry, "無法保存站台偏好。"))
		}
		store.update(key, func(e *session) {
			e.siteID = siteID
			e.projects = projects
			e.projectID = projectID
			e.boards = boards
			e.boardID = boardID
		})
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
		if !hasProject(entry.projects, projectID) {
			return c.Status(400).Render("home", homeData(entry, "無效的專案選擇。"))
		}
		boards, boardID, err := restoreProjectScope(c.Context(), p, prefs, entry.accountID, entry.token, entry.siteID, projectID)
		if err != nil {
			return c.Status(502).Render("home", homeData(entry, "無法取得該專案的 Scrum Board 清單。"))
		}
		if err := prefs.saveProject(entry.accountID, entry.siteID, projectID); err != nil {
			return c.Status(500).Render("home", homeData(entry, "無法保存專案偏好。"))
		}
		store.update(key, func(e *session) {
			e.projectID = projectID
			e.boards = boards
			e.boardID = boardID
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
		if err != nil || boardID <= 0 || !hasBoard(entry.boards, boardID) {
			return c.Status(400).Render("home", homeData(entry, "無效的 Board 選擇。"))
		}
		if err := prefs.saveBoard(entry.accountID, entry.siteID, entry.projectID, boardID); err != nil {
			return c.Status(500).Render("home", homeData(entry, "無法保存 Board 偏好。"))
		}
		store.update(key, func(e *session) {
			e.boardID = boardID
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
		if saved, err := prefs.load(signedIn.accountID); err == nil && saved.LastSiteID != "" {
			for _, s := range signedIn.sites {
				if s.ID == saved.LastSiteID {
					if projects, projectID, boards, boardID, err := restoreSiteScope(c.Context(), p, prefs, signedIn.accountID, signedIn.token, saved.LastSiteID); err == nil {
						signedIn.siteID = saved.LastSiteID
						signedIn.projects = projects
						signedIn.projectID = projectID
						signedIn.boards = boards
						signedIn.boardID = boardID
					}
					break
				}
			}
		}
		store.issue(c, signedIn, sessionCookie, "/")
		return c.Redirect().To("/")
	})
	return app
}
