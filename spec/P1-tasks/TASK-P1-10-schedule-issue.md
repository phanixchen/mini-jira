# TASK-P1-10 將既有票加入目標 Sprint

**What to build:** 使用者從側欄將既有票加入所選 Sprint，看得到排程結果與目標名稱。

**Blocked by:** [TASK-P1-04 查看 Sprint 看板](TASK-P1-04-sprint-board.md)、[TASK-P1-07 在側欄查看候選票](TASK-P1-07-issue-detail.md)

**Status:** done

## Subtasks

- [x] 依看板選擇在側欄顯示目標 Sprint 名稱；零個進行中 Sprint 時停用排程，多個時使用明確選定的目標。
- [x] 核對目前站台、專案、目標票與 Sprint 後執行排程，允許符合專案範圍但不符合 Board Filter 的票。
- [x] 局部顯示成功與目標名稱或失敗原因；保留清單和已載入的看板畫面。

## Acceptance criteria

- [x] 各挑一張符合及不符合 Board Filter 的同專案票，兩張皆能加入同一 Sprint。
- [x] 返回看板仍保留舊畫面；手動重新載入後，這兩張票中只有符合 Board Filter 的可見。
- [x] 沒有可用目標時不送出排程；越界寫入不會送往 Jira。
