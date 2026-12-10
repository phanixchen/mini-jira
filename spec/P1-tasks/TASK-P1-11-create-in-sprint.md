# TASK-P1-11 開票時排入 Sprint 與失敗重試

**What to build:** 使用者從看板或清單開票時決定是否排入 Sprint；部分成功時仍可找到已建立的票。

**Blocked by:** [TASK-P1-03 在目前專案開票](TASK-P1-03-create-issue.md)、[TASK-P1-04 查看 Sprint 看板](TASK-P1-04-sprint-board.md)、[TASK-P1-05 用 JQL 或已存 Filter 查票](TASK-P1-05-issue-search.md)

**Status:** done

## Subtasks

- [x] 看板開票預選所選 Sprint；清單開票由使用者決定是否加入。表單顯示目標名稱，無 Sprint 時仍可開未排程的票。
- [x] 取得新票 Key 後保留其連結以及原目標 Sprint，再處理排程結果。
- [x] 排程失敗時顯示已建立的 Key、目標 Sprint 與原因，提供只針對該票和原 Sprint 的重試操作。

## Acceptance criteria

- [x] 從看板與清單分別開票，核對表單預設及 Jira 最終 Sprint；未選擇排程時只建立票。
- [x] 模擬開票成功但加入失敗，仍可開啟已建立的票。按重試只重送對原 Key、原 Sprint 的排程，整段只建立一張票。
