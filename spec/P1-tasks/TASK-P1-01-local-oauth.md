# TASK-P1-01 本機啟動與 OAuth 登入

**What to build:** 使用者在本機開啟工作台，以自己的 Atlassian 帳號授權後看到可用站台。

**Blocked by:** None（可立即開始）

**Status:** done

## Subtasks

- [x] 用 Go、Fiber v3 與 github.com/gofiber/template/html/v3 提供本機首頁及登入入口。
- [x] 串接 Jira Cloud OAuth 2.0（3LO）授權與回呼，將登入請求與回呼綁定到同一個工作階段，由後端保管憑證。
- [x] 以授權結果讀取可用 Jira 站台，顯示站台名稱；處理拒絕授權與無可用站台的情況。

## Acceptance criteria

- [x] 從未登入首頁完成授權後，看得到該帳號有權使用的站台。
- [x] 取消授權時可回到登入入口；無效的回呼不會建立已登入的工作階段。
