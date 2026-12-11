# Mini Jira

[繁體中文](README.md) | **English**

A lightweight, locally hosted personal Jira workspace. Sign in via Atlassian OAuth 2.0 (3LO) to browse and manage authorized Jira Cloud sites with a fraction of the browser overhead.

## Performance Benchmark (vs. Native Jira Cloud)

Measured on the same Jira Cloud project and Sprint board using the browser Task Manager (`Shift + Esc`) and DevTools Performance monitor (actual numbers may vary by project size and workflow):

| Metric | Native Jira Cloud (Single Tab) | Mini Jira | Difference |
| --- | --- | --- | --- |
| **LCP (Largest Contentful Paint)** | `2.27 s` (Soft Nav) | **`0.46 s`** | **~5× faster** |
| **CLS (Cumulative Layout Shift)** | `0.00` | **`0`** | Zero layout shift |
| **JS Heap Size** | `167 MB` | **`5.2 MB`** | **~97% smaller (~1/32)** |
| **DOM Nodes** | `27,677` | **`14,207`** | **Nearly half** |
| **Browser Tab Memory** | `679 MB` | **`72 MB`** (`41 MB` for standalone issue tab) | **~89% less** |
| **Cumulative CPU Time** | `1m 08s` | **`14s`** (`1s` for standalone issue tab) | **~79% less** |
| **Idle CPU Usage** | `1%` (frequent background spikes) | **`1%`** (brief spikes only during interaction) | Quieter when idle |

## Prerequisites

- Go 1.26 or later
- An Atlassian account with access to the target Jira Cloud site

## Atlassian OAuth 2.0 (3LO) Setup Guide

1. **Create an OAuth 2.0 Integration**
   - Go to the [Atlassian Developer Console](https://developer.atlassian.com/console/myapps/) and sign in with your Atlassian account.
   - Click **Create** → **OAuth 2.0 integration**, enter an app name (e.g. `mini-jira-local`), and create it.

2. **Configure Permissions**
   - In the left sidebar, click **Permissions**, then add and configure these two APIs:
   - **User Identity API**: click **Add** → **Configure**, and enable:
     - `read:me`
   - **Jira API**: click **Add** → **Configure**:
     - Under **Classic scopes**, enable:
       - `read:jira-work`
       - `read:jira-user`
       - `write:jira-work`
     - Under **Granular scopes**, search for and enable:
       - `read:project:jira`
       - `read:issue-details:jira`
       - `read:jql:jira`
       - `read:board-scope:jira-software`
       - `read:board-scope.admin:jira-software`
       - `read:sprint:jira-software`
       - `write:sprint:jira-software`
     - Click **Save**.

3. **Set the Callback URL**
   - In the left sidebar, click **Authorization** → **OAuth 2.0 (3LO)** → **Configure** (or **Add**).
   - Set **Callback URL** to:
     ```
     http://localhost:9001/oauth/callback
     ```
   - Click **Save changes**.

4. **Copy Client ID & Secret and Create `.env`**
   - In the left sidebar, click **Settings** and copy the **Client ID** and **Secret**.
   - In the repository root, copy `.env.example` to `.env` (already in `.gitignore`, never committed) and fill in:
     ```env
     ATLASSIAN_CLIENT_ID=your-client-id
     ATLASSIAN_CLIENT_SECRET=your-client-secret
     ```

5. **Run and Sign In**
   ```powershell
   go run .
   ```
   Open [http://localhost:9001](http://localhost:9001), click the Atlassian sign-in button, select the Jira site you want to authorize, and approve access.
   - Always use `http://localhost:9001` (do not mix with `127.0.0.1`) so the login request and OAuth callback share the same browser cookie.
   - If you add or remove scopes in the Developer Console later, restart `go run .` and sign in again so the new token includes the updated permissions.

## Local Data & Development Settings

- **Preferences & Project Shortcuts Storage**: Scope preferences (last selected site/project/board) and saved project shortcuts are stored in `./.mini-jira/` inside the repo directory (already in `.gitignore`; stays portable when copying the project folder).
- **Template Hot Reload**: When editing `views/*.html`, add `DEV_RELOAD=1` to `.env` and restart `go run .` once. Subsequent HTML edits take effect on browser refresh (F5).
- **Auth & Testing**: OAuth tokens live in process memory only; restarting the server or letting the token expire requires signing in again. Run `go test ./...` to verify the full flow against local mock servers.

## Disclaimer & Trademarks

- This project is an independent, unofficial third-party tool and is not affiliated with, sponsored by, or endorsed by Atlassian Pty Ltd. or Jira.
- "Atlassian" and "Jira" are registered trademarks of Atlassian Pty Ltd.
- This software is provided "AS IS", without warranty of any kind, express or implied. You assume all risks associated with using this tool to access or modify Jira data.

## License

Licensed under the [GNU Affero General Public License v3.0 (AGPL-3.0)](LICENSE).
- Free to use and modify for personal or internal organizational use, provided you retain the original attribution and license notice.
- If you modify this project and make it available over a network (e.g., as a SaaS), AGPL-3.0 requires you to release the complete modified source code under the same license.
