# TASK-P1-12 完整沿用流程與記憶體驗收

**What to build:** 使用者以日常沿用流程驗收工作台，取得與 Jira 原生分頁可比較的記憶體量測紀錄。

**Blocked by:** [TASK-P1-06 保存常用查詢捷徑](TASK-P1-06-query-shortcuts.md)、[TASK-P1-08 修改欄位並保留清單位置](TASK-P1-08-edit-issue.md)、[TASK-P1-09 執行 Jira 狀態轉換](TASK-P1-09-transition-issue.md)、[TASK-P1-10 將既有票加入目標 Sprint](TASK-P1-10-schedule-issue.md)

**Status:** in-progress（自動化端對端流程已完成；待真實瀏覽器＋Jira Cloud 記憶體實測）

## Subtasks

- [ ] 準備同一批候選票、對應的常用捷徑及目標 Sprint，確認比較使用同一瀏覽器。
- [x] 走完選站台與專案、選 Board、點捷徑、人工挑票、改欄位、加入 Sprint、轉換狀態、返回看板並手動重新載入。（已由 `TestFullReuseAcceptanceJourney` 端對端驗證，實機手冊見 `docs/acceptance/TASK-P1-12-reuse-acceptance.md`）
- [ ] 記錄流程結果與使用者可見的異常；在相同操作階段量測工作台與 Jira 原生分頁的記憶體用量。

## Acceptance criteria

- [x] 完整流程使用同一個工作台分頁與同一張票；核對 Key、欄位、Sprint、最終狀態及看板可見性。（自動化端對端驗證通過）
- [ ] 紀錄包含兩邊的記憶體數值、瀏覽器、票數及量測時機，可重做比較；不設定未約定的 MB 門檻。
