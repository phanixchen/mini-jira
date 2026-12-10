# TASK-P1-05 用 JQL 或已存 Filter 查票

**What to build:** 使用者選好 Board 後可搜尋整個目前專案，逐批掃描候選票。

**Blocked by:** [TASK-P1-02 切換站台、專案與常用 Board](TASK-P1-02-site-project-board.md)

**Status:** done

## Subtasks

- [x] 提供 JQL 輸入與 Jira 已存 Filter 選擇入口；有 Board 即可查詢，包含沒有進行中 Sprint 的情況。
- [x] 後端將查詢限於目前站台與專案，保留 JQL 的 OR 語意及排序；呈現 Key、標題、狀態、負責人與 Sprint。
- [x] 每批最多讀取 50 張；「載入更多」追加下一批，變更查詢或按「重新查詢」從第一批開始。

## Acceptance criteria

- [x] 未選 Board 時無法執行查詢；選好 Board 後可以查到不符合 Board Filter 的同專案票。
- [x] 使用含 OR、排序及跨專案條件的 JQL 或 Filter，結果仍維持原條件與排序，只包含目前專案。
- [x] 以超過 100 筆結果驗證連續載入及重查；無結果、條件錯誤與讀取失敗可區分。
