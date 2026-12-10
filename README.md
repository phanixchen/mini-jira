# Mini Jira

在本機啟動個人工作台，以 Atlassian OAuth 登入並查看已授權的 Jira Cloud 站台。

1. 安裝 Go 1.26 或更新版本。
2. 在 [Atlassian developer console](https://developer.atlassian.com/console/myapps/) 建立 OAuth 2.0（3LO）應用，加入 User Identity API 的 `read:me` 與 Jira API 的 `read:jira-work`、`read:jira-user`、`write:jira-work`、`read:project:jira`、`read:issue-details:jira`、`read:jql:jira`、`read:board-scope:jira-software`、`read:board-scope.admin:jira-software`、`read:sprint:jira-software`、`write:sprint:jira-software` 權限。將 Callback URL 設為 `http://localhost:9001/oauth/callback`。
3. 複製 `.env.example` 為 `.env`（已加入 `.gitignore`，不會被提交）並填入 `ATLASSIAN_CLIENT_ID` 與 `ATLASSIAN_CLIENT_SECRET`，接著直接執行：

   ~~~powershell
   go run .
   ~~~

4. 開啟 [本機工作台](http://localhost:9001)，點選「以 Atlassian 帳號登入」。請使用此網址，使登入請求與回呼共用同一個瀏覽器 cookie。

授權憑證留在程式記憶體。重啟程式或授權到期後需重新登入。執行 `go test ./...` 可用本機模擬服務驗證登入流程。
