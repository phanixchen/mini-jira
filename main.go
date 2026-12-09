package main

import (
	"log"
	"net/http"
	"os"
	"time"
)

func main() {
	p := provider{
		clientID:     os.Getenv("ATLASSIAN_CLIENT_ID"),
		secret:       os.Getenv("ATLASSIAN_CLIENT_SECRET"),
		tokenURL:     "https://auth.atlassian.com/oauth/token",
		resourcesURL: "https://api.atlassian.com/oauth/token/accessible-resources",
		client:       &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	if p.clientID == "" || p.secret == "" {
		log.Fatal("請設定 ATLASSIAN_CLIENT_ID 和 ATLASSIAN_CLIENT_SECRET。")
	}
	log.Println("Mini Jira: http://localhost:3000")
	log.Fatal(newApp(p).Listen("127.0.0.1:3000"))
}
