# TASK-P1-04 查看 Sprint 看板

**What to build:** 使用者在首頁選擇進行中的 Sprint，依狀態掃視卡片並手動更新。

**Blocked by:** [TASK-P1-02 切換站台、專案與常用 Board](TASK-P1-02-site-project-board.md)

**Status:** done

## Subtasks

- [x] 讀取所選 Board 的進行中 Sprint。零個時顯示空狀態，一個時自動選用，多個時提供目標選擇器。
- [x] 依 Board Filter、所選 Sprint 及目前專案載入卡片；依狀態分欄並顯示 Key、標題、負責人、點數及 Jira 連結。
- [x] 保留目前看板畫面，提供「重新載入看板」，切換不同站台、專案、Board 或 Sprint 時顯示相符內容。

## Acceptance criteria

- [x] 以零個、一個、兩個進行中 Sprint 驗證空狀態、自動選用及人工選擇；選擇後顯示目標名稱。
- [x] 跨專案 Board 只顯示目前專案且符合 Board Filter 的卡片。
- [x] 返回同一個已載入看板時保持原畫面，按重新載入才反映 Jira 最新資料。
