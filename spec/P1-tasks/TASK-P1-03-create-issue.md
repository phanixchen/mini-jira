# TASK-P1-03 在目前專案開票

**What to build:** 使用者選好專案後即可建立一張未排入 Sprint 的票，並從結果開啟 Jira 原頁。

**Blocked by:** [TASK-P1-02 切換站台、專案與常用 Board](TASK-P1-02-site-project-board.md)

**Status:** done

## Subtasks

- [x] 提供以目前專案為目標的開票表單，可選常用票種並填寫該票種可用的標題、純文字描述、負責人、優先級及點數。
- [x] 依站台、專案、票種及權限核對可提交的欄位；特殊必填欄位提供 Jira 開票入口。
- [x] 由後端建立 issue，回傳已建立的 Key 與連結；將欄位錯誤或權限失敗顯示在表單。

## Acceptance criteria

- [x] 已選專案但未選 Board 時，可以成功建立未排 Sprint 的票。
- [x] 新票位於畫面選定的站台與專案，回傳的 Key 可開啟對應 Jira 原頁。
- [x] 提交越界目標時不會向 Jira 寫入；Jira 拒絕建立時不顯示成功。
