package main

import (
	"crypto/rand"
	"embed"
	"io/fs"
	"net/http"
	"net/url"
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
	state   string
	token   string
	sites   []site
	expires time.Time
}

type sessions struct {
	sync.Mutex
	entries map[string]session
}

func (e session) expired(now time.Time) bool {
	return !e.expires.After(now)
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

func newApp(p provider) *fiber.App {
	views, err := fs.Sub(pages, "views")
	if err != nil {
		panic(err)
	}
	app := fiber.New(fiber.Config{Views: html.NewFileSystem(http.FS(views), ".html")})
	store := sessions{entries: make(map[string]session)}
	app.Use(func(c fiber.Ctx) error {
		c.Set("Cache-Control", "no-store")
		c.Set("Referrer-Policy", "no-referrer")
		return c.Next()
	})
	app.Get("/", func(c fiber.Ctx) error {
		entry := store.current(c.Cookies(sessionCookie))
		return c.Render("home", fiber.Map{"SignedIn": entry.token != "", "Sites": entry.sites})
	})
	app.Get("/login", func(c fiber.Ctx) error {
		state := rand.Text()
		store.issue(c, session{state: state, expires: time.Now().Add(10 * time.Minute)}, "jira_login_"+state, callbackPath)
		q := url.Values{
			"audience": {"api.atlassian.com"}, "scope": {jiraScope}, "prompt": {"consent"},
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
		store.issue(c, signedIn, sessionCookie, "/")
		return c.Redirect().To("/")
	})
	return app
}
