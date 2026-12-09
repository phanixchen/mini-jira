# Mini Jira

在本機啟動個人工作台，以 Atlassian OAuth 登入並查看已授權的 Jira Cloud 站台。

1. 安裝 Go 1.26 或更新版本。
2. 在 [Atlassian developer console](https://developer.atlassian.com/console/myapps/) 建立 OAuth 2.0（3LO）應用，加入 User Identity API 的 `read:me` 與 Jira API 的 `read:jira-work`、`read:jira-user`、`write:jira-work`、`read:project:jira`、`read:board-scope:jira-software`、`read:sprint:jira-software`、`write:sprint:jira-software` 權限。將 Callback URL 設為 `http://localhost:3000/oauth/callback`。
3. 在啟動程式的 PowerShell 工作階段設定 `ATLASSIAN_CLIENT_ID` 與 `ATLASSIAN_CLIENT_SECRET`。可用以下指令輸入，避免把密鑰寫入命令歷史：

   ~~~powershell
   $env:ATLASSIAN_CLIENT_ID = Read-Host 'Client ID'
   $credential = Get-Credential -UserName 'mini-jira' -Message '在密碼欄輸入 Client Secret'
   $env:ATLASSIAN_CLIENT_SECRET = $credential.GetNetworkCredential().Password
   go run .
   ~~~

4. 開啟 [本機工作台](http://localhost:3000)，點選「以 Atlassian 帳號登入」。請使用此網址，使登入請求與回呼共用同一個瀏覽器 cookie。

授權憑證留在程式記憶體。重啟程式或授權到期後需重新登入。執行 `go test ./...` 可用本機模擬服務驗證登入流程。
