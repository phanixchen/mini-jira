# TASK-P1-02 切換站台、專案與常用 Board

**What to build:** 使用者在頂端選擇站台、專案及 Scrum Board，切回先前站台可接續工作。

**Blocked by:** [TASK-P1-01 本機啟動與 OAuth 登入](TASK-P1-01-local-oauth.md)

**Status:** done

## Subtasks

- [x] 串接站台內專案與專案可用 Scrum Board 的選擇器，顯示目前三層名稱。
- [x] 依帳號及站台保存上次的專案，依帳號、站台及專案保存可更換的常用 Board。
- [x] 切換上層選項時清除舊範圍畫面，恢復新範圍內有效的選擇；尚未設定 Board 時顯示選擇器。

## Acceptance criteria

- [x] 首次進入可依序選擇三層；可停在已選專案、未選 Board 的狀態。
- [x] 在 A、B 站台各選專案與 Board，再切回 A 或重啟程式，能恢復 A 的偏好。
- [x] 更換一個專案的 Board 不會改變其他專案或其他站台的偏好。
