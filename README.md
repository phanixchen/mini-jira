# Mini Jira

**繁體中文** | [English](README.en.md)

在本機啟動個人輕量 Jira 工作台，透過 Atlassian OAuth 2.0（3LO）登入並操作已授權的 Jira Cloud 站台。

## 效能實測（vs 原生 Jira Cloud）

以下為同一個 Jira Cloud 專案與 Sprint 看板下，透過瀏覽器工作管理員（`Shift + Esc`）與 DevTools Performance monitor 實際量測的比較數據（實際數值會依專案規模與操作情境略有差異）：

| 指標 | 原生 Jira Cloud（單一分頁） | Mini Jira | 差異 |
| --- | --- | --- | --- |
| **LCP（最大內容繪製）** | `2.27 s`（Soft Nav） | **`0.46 s`** | **快約 5 倍** |
| **CLS（版面位移）** | `0.00` | **`0`** | 皆無版面跳動 |
| **JS Heap 大小** | `167 MB` | **`5.2 MB`** | **減少約 97%（約 1/32）** |
| **DOM 節點數** | `27,677` | **`14,207`** | **約少一半** |
| **瀏覽器分頁總記憶體** | `679 MB` | **`72 MB`**（獨立票頁 `41 MB`） | **減少約 89%** |
| **累計 CPU 時間** | `1 分 08 秒` | **`14 秒`**（獨立票頁 `1 秒`） | **減少約 79%** |
| **待機 CPU 使用率** | `1%`（背景常週期性飆高） | **`1%`**（僅操作當下短暫波動） | 待機更安靜 |

## 前置需求

- Go 1.26 或更新版本
- 可存取目標 Jira Cloud 站台的 Atlassian 帳號

## Atlassian OAuth 2.0（3LO）詳細設定步驟

1. **建立 OAuth 2.0 應用**
   - 前往 [Atlassian Developer Console](https://developer.atlassian.com/console/myapps/) 並以你的 Atlassian 帳號登入。
   - 點選 **Create** → **OAuth 2.0 integration**，輸入應用名稱（例如 `mini-jira-local`）並建立。

2. **設定權限（Permissions）**
   - 在左側選單點選 **Permissions**，依序新增並設定以下兩個 API：
   - **User Identity API**：點 **Add** → **Configure**，勾選：
     - `read:me`
   - **Jira API**：點 **Add** → **Configure**：
     - 切換到 **Classic scopes**，勾選：
       - `read:jira-work`
       - `read:jira-user`
       - `write:jira-work`
     - 切換到 **Granular scopes**，搜尋並勾選：
       - `read:project:jira`
       - `read:issue-details:jira`
       - `read:jql:jira`
       - `read:board-scope:jira-software`
       - `read:board-scope.admin:jira-software`
       - `read:sprint:jira-software`
       - `write:sprint:jira-software`
     - 按下 **Save** 儲存權限設定。

3. **設定 Callback URL**
   - 在左側選單點選 **Authorization** → **OAuth 2.0 (3LO)** → **Configure**（或 **Add**）。
   - 將 **Callback URL** 填入：
     ```
     http://localhost:9001/oauth/callback
     ```
   - 按下 **Save changes**。

4. **取得 Client ID 與 Secret 並建立 `.env`**
   - 在左側選單點選 **Settings**，複製 **Client ID** 與 **Secret**。
   - 在專案根目錄複製 `.env.example` 為 `.env`（已加入 `.gitignore`，不會被提交），填入：
     ```env
     ATLASSIAN_CLIENT_ID=你的-client-id
     ATLASSIAN_CLIENT_SECRET=你的-client-secret
     ```

5. **啟動並登入**
   ```powershell
   go run .
   ```
   開啟 [http://localhost:9001](http://localhost:9001)，點選「以 Atlassian 帳號登入」，在 Atlassian 授權頁選擇要授權的 Jira 站台並同意即可開始使用。
   - 請務必使用 `http://localhost:9001`（不要混用 `127.0.0.1`），確保登入請求與 OAuth 回呼共用同一個瀏覽器 cookie。
   - 若之後在 Developer Console 增減過 scopes，請重啟 `go run .` 並重新登入一次，新的 token 才會包含更新後的權限。

## 本機資料與開發設定

- **偏好與專案捷徑儲存位置**：工作範圍偏好（上次選擇的站台／專案／Board）與專案捷徑皆儲存在專案目錄內的 `./.mini-jira/`（已加入 `.gitignore`，不會被提交，整包複製專案資料夾時可直接帶走）。
- **前端範本熱重載**：開發調整 `views/*.html` 時，可在 `.env` 加入 `DEV_RELOAD=1` 並重啟一次 `go run .`，之後修改 HTML 只需瀏覽器按 F5 即可即時生效。
- **授權與測試**：授權憑證留在程式記憶體，重啟程式或授權到期後需重新登入。執行 `go test ./...` 可用本機模擬服務驗證完整流程。

## 免責與商標聲明

- 本專案為獨立開發的非官方第三方工具，與 Atlassian Pty Ltd. 或 Jira 無任何官方關聯、贊助或背書關係。
- 「Atlassian」與「Jira」皆為 Atlassian Pty Ltd. 之註冊商標。
- 本軟體以「現狀（AS IS）」提供，不附帶任何明示或默示之擔保；使用本工具操作 Jira 資料之風險由使用者自行承擔。

## 授權（License）

本專案採用 [GNU Affero General Public License v3.0 (AGPL-3.0)](LICENSE) 授權。
- 可自由於個人或組織內部使用與修改，並請保留原始出處與授權聲明。
- 若修改本專案並透過網路對外提供服務（例如 SaaS），依 AGPL-3.0 條款須同步以相同授權公開修改後的完整原始碼。
