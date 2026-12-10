# TASK-P1-06 保存常用查詢捷徑

**What to build:** 使用者能從首頁一鍵執行常用 Filter 或自訂 JQL，重啟後仍保有專案捷徑。

**Blocked by:** [TASK-P1-05 用 JQL 或已存 Filter 查票](TASK-P1-05-issue-search.md)

**Status:** done

## Subtasks

- [x] 將捷徑保存為本機 JSON，依 accountId 雜湊、cloudId、專案 ID 分層；固定 UUID 作為檔名，另存顯示名稱與類型。
- [x] 支援為 Filter ID 或完整自訂 JQL 命名及改名，並可修改自訂 JQL。
- [x] 顯示目前專案的捷徑；點擊時執行最新查詢並從第一批開始，Filter 捷徑解析當下的 Jira 定義。

## Acceptance criteria

- [x] 重啟後仍能執行捷徑；改名保留同一 UUID，不產生第二個捷徑。
- [x] 不同帳號、站台或專案的同名捷徑互不影響；切回專案能看到原捷徑。
- [x] Jira Filter 變更後捷徑取得新結果；修改自訂 JQL 只影響該捷徑。
