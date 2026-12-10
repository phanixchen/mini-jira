# TASK-P1-12 完整沿用流程與記憶體驗收紀錄

## 1. 自動化端對端沿用流程驗收（本機整合測試）

- **測試項目：** `TestFullReuseAcceptanceJourney`（[app_test.go](../../app_test.go)）
- **驗證範圍：** 在單一工作台分頁 session 內，針對同一張候選票（`ALP-83`，含富文字描述）依序完成：
  1. Atlassian OAuth 登入
  2. 選擇站台（`Alpha Site`）→ 專案（`Alpha Project`）→ Scrum Board（`Alpha Scrum`，自動選用 `Sprint 51`）
  3. 建立並一鍵執行專案捷徑（「候選票」）
  4. 以局部側欄（`X-Mini-Jira-Drawer: 1`）開啟 `ALP-83`
  5. 修改標題（`Reused Payment Fix`）、負責人（`Alice`）與點數（`3`），驗證僅提交變更欄位並保留原 Key 與富文字描述
  6. 加入目標 Sprint（`Sprint 51`）
  7. 執行狀態轉換（`To Do` → `In Progress`）
  8. 關閉側欄返回畫面，確認查詢清單零次重查且看板維持舊快取
  9. 手動點擊「重新載入看板」，確認 `ALP-83` 以原 Key、更新後標題／負責人／點數／狀態出現在看板上
- **結果：** 通過（`go test -v ./...` 全部 34 項測試通過，無流程異常）。

---

## 2. 真實瀏覽器與 Jira Cloud 記憶體用量比較（可重做操作手冊）

> 本驗收**不設定未約定的 MB 門檻**，以同一瀏覽器、同一批候選票、相同操作階段記錄「Mini Jira 工作台」與「Jira 原生分頁」的實測記憶體用量。

### 前置準備
1. 確認已於 Atlassian Developer Console 開通 [README.md](../../README.md) 所需 OAuth scopes，並以 `go run .` 啟動本機工作台（`http://localhost:3000`）。
2. 準備同一批候選票（建議 50～100 張）、對應的常用 Filter／JQL 捷徑與一個進行中的目標 Sprint。
3. 使用**同一個瀏覽器**（例如 Chrome 或 Edge），開啟瀏覽器內建工作管理員（Windows：`Shift + Esc`）觀察「記憶體使用量（Memory footprint）」。

### 量測時機與步驟
1. **階段 A（初始進入看板）**：
   - Mini Jira：單一分頁登入後選好站台、專案、Board 並載入 Sprint 看板。
   - Jira 原生：開啟同一個專案的 Active Sprint 看板分頁。
2. **階段 B（載入候選票清單）**：
   - Mini Jira：在同一分頁點選常用捷徑載入候選票（若有超過 50 張可點一次「載入更多」）。
   - Jira 原生：依日常習慣開啟 Issue Search / Filter 分頁載入同一批候選票。
3. **階段 C（挑票並完成沿用操作）**：
   - Mini Jira：於同頁側欄開啟目標候選票 → 改欄位 → 加入目標 Sprint → 轉換狀態 → 關閉側欄。
   - Jira 原生：開啟該張候選票（新分頁或檢視畫面）完成相同的改欄位、加入 Sprint、轉換狀態。
4. **階段 D（返回看板並重新載入）**：
   - Mini Jira：於同一分頁點擊「重新載入看板」確認該票可見。
   - Jira 原生：切回看板分頁並重新整理確認該票可見。

### 實測紀錄表（請於連上真實 Jira Cloud 後填入）

- **測試日期：** `YYYY-MM-DD`
- **瀏覽器與版本：** `例如 Chrome 13x / Edge 13x（Windows）`
- **候選票數：** `例如 100 張（載入 2 批）`
- **目標票 Key / 目標 Sprint：** `例如 PROJ-123 / Sprint 24`

| 量測時機 | Mini Jira 工作台（單一分頁） | Jira 原生分頁（加總各分頁） | 備註／可見異常 |
|---|---:|---:|---|
| 階段 A：初始進入看板 | `___ MB` | `___ MB`（`__` 分頁） | |
| 階段 B：載入候選清單 | `___ MB` | `___ MB`（`__` 分頁） | |
| 階段 C：挑票改欄位／加 Sprint／轉狀態 | `___ MB` | `___ MB`（`__` 分頁） | |
| 階段 D：返回看板並手動重新載入 | `___ MB` | `___ MB`（`__` 分頁） | |

- **驗收核對項目：**
  - [ ] 完整流程使用同一個 Mini Jira 分頁與同一張票
  - [ ] 核對最終 Key、欄位（標題／負責人／點數／未編輯之富文字描述）、Sprint、最終狀態及看板可見性
  - [ ] 記錄所有使用者可見異常（若無請填「無」）
