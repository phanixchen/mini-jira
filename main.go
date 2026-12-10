package main

import (
	"bufio"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func loadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		if k != "" && os.Getenv(k) == "" {
			_ = os.Setenv(k, v)
		}
	}
}

func defaultDataDir() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return filepath.Join(".", ".mini-jira")
	}
	return filepath.Join(dir, "mini-jira")
}

func main() {
	loadDotEnv(".env")
	p := provider{
		clientID:     os.Getenv("ATLASSIAN_CLIENT_ID"),
		secret:       os.Getenv("ATLASSIAN_CLIENT_SECRET"),
		tokenURL:     "https://auth.atlassian.com/oauth/token",
		meURL:        "https://api.atlassian.com/me",
		resourcesURL: "https://api.atlassian.com/oauth/token/accessible-resources",
		jiraBaseURL:  "https://api.atlassian.com/ex/jira",
		client:       &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	if p.clientID == "" || p.secret == "" {
		log.Fatal("請在 .env 或環境變數設定 ATLASSIAN_CLIENT_ID 和 ATLASSIAN_CLIENT_SECRET。")
	}
	log.Println("Mini Jira:", baseURL)
	log.Fatal(newApp(p, defaultDataDir()).Listen("127.0.0.1:" + port))
}
