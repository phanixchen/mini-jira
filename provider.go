package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const jiraScope = "read:jira-work"
const jiraWriteScope = "write:jira-work"
const oauthScope = "read:me read:jira-work read:jira-user write:jira-work read:project:jira read:board-scope:jira-software read:sprint:jira-software"

type provider struct {
	clientID, secret       string
	tokenURL, resourcesURL string
	meURL, jiraBaseURL     string
	client                 *http.Client
}

type site struct {
	ID     string
	Name   string
	URL    string
	Scopes []string
}

type project struct {
	ID   string `json:"id"`
	Key  string `json:"key"`
	Name string `json:"name"`
}

type board struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

type sprint struct {
	ID    int    `json:"id"`
	Name  string `json:"name"`
	State string `json:"state"`
}

type boardCard struct {
	Key      string
	Summary  string
	Status   string
	Assignee string
	Points   string
	URL      string
}

type issueType struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Subtask bool   `json:"subtask"`
}

type fieldOption struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type assignableUser struct {
	AccountID   string `json:"accountId"`
	DisplayName string `json:"displayName"`
}

type createFieldMeta struct {
	FieldID         string `json:"fieldId"`
	Name            string `json:"name"`
	Required        bool   `json:"required"`
	HasDefaultValue bool   `json:"hasDefaultValue"`
	Schema          struct {
		Type   string `json:"type"`
		System string `json:"system"`
		Custom string `json:"custom"`
	} `json:"schema"`
	AllowedValues []json.RawMessage `json:"allowedValues"`
}

func (f createFieldMeta) options() []fieldOption {
	var opts []fieldOption
	for _, raw := range f.AllowedValues {
		var opt fieldOption
		if json.Unmarshal(raw, &opt) == nil && opt.ID != "" {
			opts = append(opts, opt)
		}
	}
	return opts
}

type issueDraft struct {
	ProjectID          string
	IssueTypeID        string
	Summary            string
	Description        string
	AssigneeAccountID  string
	PriorityID         string
	StoryPointsFieldID string
	StoryPoints        *float64
}

type createdIssue struct {
	ID  string `json:"id"`
	Key string `json:"key"`
}

type jiraError struct {
	StatusCode int
	Message    string
}

func (e jiraError) Error() string {
	return e.Message
}

func (p provider) authorize(ctx context.Context, code string) (session, error) {
	payload, err := json.Marshal(map[string]string{
		"client_id": p.clientID, "client_secret": p.secret, "code": code,
		"redirect_uri": callbackURL, "grant_type": "authorization_code",
	})
	if err != nil {
		return session{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.tokenURL, bytes.NewReader(payload))
	if err != nil {
		return session{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	var result struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := p.readJSON(req, &result); err != nil {
		return session{}, err
	}
	if result.AccessToken == "" || result.ExpiresIn <= 0 {
		return session{}, errors.New("invalid token response")
	}
	expires := time.Now().Add(time.Duration(result.ExpiresIn) * time.Second)
	meReq, err := http.NewRequestWithContext(ctx, http.MethodGet, p.meURL, nil)
	if err != nil {
		return session{}, err
	}
	meReq.Header.Set("Authorization", "Bearer "+result.AccessToken)
	var me struct {
		AccountID string `json:"account_id"`
	}
	if err := p.readJSON(meReq, &me); err != nil {
		return session{}, err
	}
	if me.AccountID == "" {
		return session{}, errors.New("missing account_id")
	}
	resources, err := http.NewRequestWithContext(ctx, http.MethodGet, p.resourcesURL, nil)
	if err != nil {
		return session{}, err
	}
	resources.Header.Set("Authorization", "Bearer "+result.AccessToken)
	var sites []site
	if err := p.readJSON(resources, &sites); err != nil {
		return session{}, err
	}
	sites = slices.DeleteFunc(sites, func(s site) bool { return s.ID == "" || !slices.Contains(s.Scopes, jiraScope) })
	return session{accountID: me.AccountID, token: result.AccessToken, sites: sites, expires: expires}, nil
}

func fetchPages[T any](ctx context.Context, p provider, token string, pageURL func(startAt int) string) ([]T, error) {
	var all []T
	startAt := 0
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, pageURL(startAt), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		var page struct {
			Values []T   `json:"values"`
			IsLast *bool `json:"isLast"`
		}
		if err := p.readJSON(req, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Values...)
		if page.IsLast == nil || *page.IsLast || len(page.Values) == 0 {
			break
		}
		startAt += len(page.Values)
	}
	return all, nil
}

func (p provider) projects(ctx context.Context, token, siteID string) ([]project, error) {
	base := strings.TrimRight(p.jiraBaseURL, "/")
	raw, err := fetchPages[project](ctx, p, token, func(startAt int) string {
		return fmt.Sprintf("%s/%s/rest/api/3/project/search?startAt=%d", base, url.PathEscape(siteID), startAt)
	})
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(raw, func(proj project) bool { return proj.ID == "" }), nil
}

func (p provider) boards(ctx context.Context, token, siteID, projectID string) ([]board, error) {
	base := strings.TrimRight(p.jiraBaseURL, "/")
	raw, err := fetchPages[board](ctx, p, token, func(startAt int) string {
		q := url.Values{
			"type":           {"scrum"},
			"projectKeyOrId": {projectID},
			"startAt":        {strconv.Itoa(startAt)},
		}
		return fmt.Sprintf("%s/%s/rest/agile/1.0/board?%s", base, url.PathEscape(siteID), q.Encode())
	})
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(raw, func(b board) bool { return b.ID <= 0 || !strings.EqualFold(b.Type, "scrum") }), nil
}

func (p provider) activeSprints(ctx context.Context, token, siteID string, boardID int) ([]sprint, error) {
	base := strings.TrimRight(p.jiraBaseURL, "/")
	raw, err := fetchPages[sprint](ctx, p, token, func(startAt int) string {
		q := url.Values{
			"state":   {"active"},
			"startAt": {strconv.Itoa(startAt)},
		}
		return fmt.Sprintf("%s/%s/rest/agile/1.0/board/%d/sprint?%s", base, url.PathEscape(siteID), boardID, q.Encode())
	})
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(raw, func(s sprint) bool { return s.ID <= 0 || !strings.EqualFold(s.State, "active") }), nil
}

func (p provider) boardEstimationField(ctx context.Context, token, siteID string, boardID int) string {
	var cfg struct {
		Estimation struct {
			Field struct {
				FieldID string `json:"fieldId"`
			} `json:"field"`
		} `json:"estimation"`
	}
	path := fmt.Sprintf("/rest/agile/1.0/board/%d/configuration", boardID)
	if err := p.getJiraJSON(ctx, token, siteID, path, &cfg); err == nil && cfg.Estimation.Field.FieldID != "" {
		return cfg.Estimation.Field.FieldID
	}
	return "customfield_10016"
}

type sprintQuery struct {
	siteID    string
	siteURL   string
	projectID string
	boardID   int
	sprintID  int
}

func nestedString(fields map[string]any, key, sub string) string {
	m, ok := fields[key].(map[string]any)
	if !ok {
		return ""
	}
	s, _ := m[sub].(string)
	return s
}

func (p provider) sprintBoardCards(ctx context.Context, token string, q sprintQuery) ([]boardCard, error) {
	pointsField := p.boardEstimationField(ctx, token, q.siteID, q.boardID)
	var cards []boardCard
	startAt := 0
	for {
		params := url.Values{
			"jql":     {"project = " + q.projectID},
			"startAt": {strconv.Itoa(startAt)},
		}
		path := fmt.Sprintf("/rest/agile/1.0/board/%d/sprint/%d/issue?%s", q.boardID, q.sprintID, params.Encode())
		var page struct {
			Total  int `json:"total"`
			Issues []struct {
				Key    string         `json:"key"`
				Fields map[string]any `json:"fields"`
			} `json:"issues"`
		}
		if err := p.getJiraJSON(ctx, token, q.siteID, path, &page); err != nil {
			return nil, err
		}
		for _, issue := range page.Issues {
			if issue.Key == "" {
				continue
			}
			if id := nestedString(issue.Fields, "project", "id"); id != "" && id != q.projectID {
				continue
			}
			summary, _ := issue.Fields["summary"].(string)
			status := nestedString(issue.Fields, "status", "name")
			if status == "" {
				status = "未分類"
			}
			assignee := nestedString(issue.Fields, "assignee", "displayName")
			if assignee == "" {
				assignee = "未指派"
			}
			points := ""
			if num, ok := issue.Fields[pointsField].(float64); ok {
				points = strconv.FormatFloat(num, 'f', -1, 64)
			}
			cards = append(cards, boardCard{
				Key:      issue.Key,
				Summary:  summary,
				Status:   status,
				Assignee: assignee,
				Points:   points,
				URL:      jiraURL(q.siteURL, "/browse/"+url.PathEscape(issue.Key)),
			})
		}
		startAt += len(page.Issues)
		if len(page.Issues) == 0 || page.Total == 0 || startAt >= page.Total {
			break
		}
	}
	return cards, nil
}

func (p provider) readJSON(req *http.Request, out any) error {
	req.Header.Set("Accept", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return parseJiraError(resp)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func parseJiraError(resp *http.Response) error {
	var body struct {
		ErrorMessages []string          `json:"errorMessages"`
		Errors        map[string]string `json:"errors"`
	}
	var parts []string
	if json.NewDecoder(resp.Body).Decode(&body) == nil {
		parts = append(parts, body.ErrorMessages...)
		for k, v := range body.Errors {
			parts = append(parts, fmt.Sprintf("%s: %s", k, v))
		}
	}
	slices.Sort(parts)
	msg := strings.Join(parts, "；")
	if msg == "" {
		msg = fmt.Sprintf("Jira 回傳 HTTP %d", resp.StatusCode)
	}
	return jiraError{StatusCode: resp.StatusCode, Message: msg}
}

func (p provider) getJiraJSON(ctx context.Context, token, siteID, path string, out any) error {
	u := fmt.Sprintf("%s/%s%s", strings.TrimRight(p.jiraBaseURL, "/"), url.PathEscape(siteID), path)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return p.readJSON(req, out)
}

func (p provider) issueTypes(ctx context.Context, token, siteID, projectID string) ([]issueType, error) {
	var all []issueType
	startAt := 0
	for {
		path := fmt.Sprintf("/rest/api/3/issue/createmeta/%s/issuetypes?startAt=%d", url.PathEscape(projectID), startAt)
		var res struct {
			IssueTypes []issueType `json:"issueTypes"`
			Values     []issueType `json:"values"`
			IsLast     *bool       `json:"isLast"`
			Total      int         `json:"total"`
		}
		if err := p.getJiraJSON(ctx, token, siteID, path, &res); err != nil {
			return nil, err
		}
		items := res.IssueTypes
		if len(items) == 0 {
			items = res.Values
		}
		all = append(all, items...)
		if len(items) == 0 || (res.IsLast != nil && *res.IsLast) || (res.IsLast == nil && (res.Total == 0 || len(all) >= res.Total)) {
			break
		}
		startAt += len(items)
	}
	return slices.DeleteFunc(all, func(it issueType) bool { return it.ID == "" || it.Subtask }), nil
}

func (p provider) createFields(ctx context.Context, token, siteID, projectID, issueTypeID string) ([]createFieldMeta, error) {
	var all []createFieldMeta
	startAt := 0
	for {
		path := fmt.Sprintf("/rest/api/3/issue/createmeta/%s/issuetypes/%s?startAt=%d", url.PathEscape(projectID), url.PathEscape(issueTypeID), startAt)
		var res struct {
			Fields []createFieldMeta `json:"fields"`
			Values []createFieldMeta `json:"values"`
			IsLast *bool             `json:"isLast"`
			Total  int               `json:"total"`
		}
		if err := p.getJiraJSON(ctx, token, siteID, path, &res); err != nil {
			return nil, err
		}
		items := res.Fields
		if len(items) == 0 {
			items = res.Values
		}
		all = append(all, items...)
		if len(items) == 0 || (res.IsLast != nil && *res.IsLast) || (res.IsLast == nil && (res.Total == 0 || len(all) >= res.Total)) {
			break
		}
		startAt += len(items)
	}
	return all, nil
}

func (p provider) assignableUsers(ctx context.Context, token, siteID, projectKey string) ([]assignableUser, error) {
	q := url.Values{"project": {projectKey}}
	var users []assignableUser
	if err := p.getJiraJSON(ctx, token, siteID, "/rest/api/3/user/assignable/search?"+q.Encode(), &users); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(users, func(u assignableUser) bool { return u.AccountID == "" }), nil
}

func (p provider) createIssue(ctx context.Context, token, siteID string, draft issueDraft) (createdIssue, error) {
	fields := map[string]any{
		"project":   map[string]string{"id": draft.ProjectID},
		"issuetype": map[string]string{"id": draft.IssueTypeID},
	}
	if draft.Summary != "" {
		fields["summary"] = draft.Summary
	}
	if draft.Description != "" {
		fields["description"] = plainTextToADF(draft.Description)
	}
	if draft.AssigneeAccountID != "" {
		fields["assignee"] = map[string]string{"accountId": draft.AssigneeAccountID}
	}
	if draft.PriorityID != "" {
		fields["priority"] = map[string]string{"id": draft.PriorityID}
	}
	if draft.StoryPointsFieldID != "" && draft.StoryPoints != nil {
		fields[draft.StoryPointsFieldID] = *draft.StoryPoints
	}
	payload, err := json.Marshal(map[string]any{"fields": fields})
	if err != nil {
		return createdIssue{}, err
	}
	u := fmt.Sprintf("%s/%s/rest/api/3/issue", strings.TrimRight(p.jiraBaseURL, "/"), url.PathEscape(siteID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return createdIssue{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	var created createdIssue
	if err := p.readJSON(req, &created); err != nil {
		return createdIssue{}, err
	}
	if created.Key == "" {
		return createdIssue{}, errors.New("missing created issue key")
	}
	return created, nil
}

func plainTextToADF(text string) map[string]any {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	content := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		if line == "" {
			content = append(content, map[string]any{"type": "paragraph", "content": []map[string]any{}})
			continue
		}
		content = append(content, map[string]any{
			"type":    "paragraph",
			"content": []map[string]any{{"type": "text", "text": line}},
		})
	}
	return map[string]any{
		"type":    "doc",
		"version": 1,
		"content": content,
	}
}
