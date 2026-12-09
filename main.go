package main

import (
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

func defaultDataDir() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return filepath.Join(".", ".mini-jira")
	}
	return filepath.Join(dir, "mini-jira")
}

func main() {
	p := provider{
		clientID:     os.Getenv("ATLASSIAN_CLIENT_ID"),
		secret:       os.Getenv("ATLASSIAN_CLIENT_SECRET"),
		tokenURL:     "https://auth.atlassian.com/oauth/token",
		meURL:        "https://api.atlassian.com/me",
		resourcesURL: "https://api.atlassian.com/oauth/token/accessible-resources",
		jiraBaseURL:  "https://api.atlassian.com/ex/jira",
		dataDir:      defaultDataDir(),
		client:       &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	if p.clientID == "" || p.secret == "" {
		log.Fatal("請設定 ATLASSIAN_CLIENT_ID 和 ATLASSIAN_CLIENT_SECRET。")
	}
	log.Println("Mini Jira:", baseURL)
	log.Fatal(newApp(p).Listen("127.0.0.1:" + port))
}
