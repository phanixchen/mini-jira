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
	"sync"
	"time"
)

const jiraScope = "read:jira-work"
const jiraWriteScope = "write:jira-work"
const oauthScope = "read:me read:jira-work read:jira-user write:jira-work read:project:jira read:issue-details:jira read:jql:jira read:board-scope:jira-software read:board-scope.admin:jira-software read:sprint:jira-software write:sprint:jira-software"
const searchBatchSize = 50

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

type issueTypeBadge struct {
	Name string
	Kind string
}

func makeIssueTypeBadge(name string) issueTypeBadge {
	name = strings.TrimSpace(name)
	if name == "" {
		return issueTypeBadge{}
	}
	lower := strings.ToLower(name)
	kind := "other"
	switch {
	case strings.Contains(lower, "epic"):
		kind = "epic"
	case strings.Contains(lower, "bug") || strings.Contains(lower, "defect") || strings.Contains(lower, "incident"):
		kind = "bug"
	case strings.Contains(lower, "story"):
		kind = "story"
	case strings.Contains(lower, "improvement") || strings.Contains(lower, "enhance") || strings.Contains(lower, "feature"):
		kind = "improvement"
	case strings.Contains(lower, "sub-task") || strings.Contains(lower, "subtask") || strings.Contains(lower, "sub task"):
		kind = "subtask"
	case strings.Contains(lower, "task"):
		kind = "task"
	}
	return issueTypeBadge{Name: name, Kind: kind}
}

type boardCard struct {
	Key        string
	Summary    string
	TypeBadge  issueTypeBadge
	Status     string
	StatusID   string
	Assignee   string
	AssigneeID string
	EpicKey    string
	Epic       string
	Points     string
	URL        string
}

type boardColumnConfig struct {
	Name      string
	StatusIDs []string
}

type boardConfiguration struct {
	EstimationFieldID string
	Columns           []boardColumnConfig
}

type savedFilter struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	JQL  string `json:"jql"`
}

type searchRow struct {
	Key         string
	Summary     string
	TypeBadge   issueTypeBadge
	Status      string
	Assignee    string
	AssigneeID  string
	EpicKey     string
	Epic        string
	Sprint      string
	Updated     string
	UpdatedSort string
	URL         string
}

type searchPage struct {
	Rows          []searchRow
	NextPageToken string
	IsLast        bool
}

var errCrossProjectIssue = errors.New("issue outside current project")

type epicOption struct {
	Key     string
	Summary string
}

func formatEpicLabel(key, summary string) string {
	key = strings.TrimSpace(key)
	summary = strings.TrimSpace(summary)
	if key != "" && summary != "" {
		return key + " " + summary
	}
	if summary != "" {
		return summary
	}
	return key
}

type issueLink struct {
	ID              string
	TypeName        string
	Direction       string // "outward" or "inward"
	Relation        string
	OptionValue     string // "outward|Blocks" or "inward|Blocks"
	TargetKey       string
	TargetSummary   string
	TargetTypeBadge issueTypeBadge
	TargetStatus    string
	TargetAssignee  string
	TargetURL       string
}

type issueLinkType struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Inward  string `json:"inward"`
	Outward string `json:"outward"`
}

type linkDirectionOption struct {
	Value string // "outward|Blocks" or "inward|Blocks"
	Label string // "blocks" or "is blocked by"
}

type issueSprint struct {
	ID    int
	Name  string
	State string
}

type epicChildIssue struct {
	Key       string
	Summary   string
	TypeBadge issueTypeBadge
	Status    string
	Assignee  string
	Updated   string
	URL       string
}

type issueDetail struct {
	Key           string
	Summary       string
	TypeBadge     issueTypeBadge
	IsEpic        bool
	Status        string
	Assignee      string
	AssigneeID    string
	EpicKey       string
	Epic          string
	Priority      string
	PriorityID    string
	Points        string
	PointsFieldID string
	Sprint        string
	SprintFieldID string
	Sprints       []issueSprint
	Description   string
	HasRichFormat bool
	Labels        []string
	EpicChildren  []epicChildIssue
	Links         []issueLink
	URL           string
}

type issueTransition struct {
	ID             string
	Name           string
	ToStatus       string
	NeedsScreen    bool
	RequiredFields []string
}

type editFieldMeta struct {
	Name   string `json:"name"`
	Schema struct {
		Type   string `json:"type"`
		System string `json:"system"`
		Custom string `json:"custom"`
	} `json:"schema"`
	AllowedValues []json.RawMessage `json:"allowedValues"`
}

func (f editFieldMeta) options() []fieldOption { return parseFieldOptions(f.AllowedValues) }

type issueDetailQuery struct {
	siteID    string
	siteURL   string
	projectID string
	boardID   int
	issueKey  string
}

type searchRequest struct {
	siteID        string
	siteURL       string
	projectID     string
	rawJQL        string
	nextPageToken string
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

func parseFieldOptions(raw []json.RawMessage) []fieldOption {
	var opts []fieldOption
	for _, item := range raw {
		var opt fieldOption
		if json.Unmarshal(item, &opt) == nil && opt.ID != "" {
			opts = append(opts, opt)
		}
	}
	return opts
}

func (f createFieldMeta) options() []fieldOption { return parseFieldOptions(f.AllowedValues) }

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
			"projectKeyOrId": {projectID},
			"includePrivate": {"true"},
			"startAt":        {strconv.Itoa(startAt)},
		}
		return fmt.Sprintf("%s/%s/rest/agile/1.0/board?%s", base, url.PathEscape(siteID), q.Encode())
	})
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(raw, func(b board) bool {
		return b.ID <= 0 || (!strings.EqualFold(b.Type, "scrum") && !strings.EqualFold(b.Type, "simple"))
	}), nil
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
		var je jiraError
		if errors.As(err, &je) && je.StatusCode == http.StatusBadRequest {
			return nil, nil
		}
		return nil, err
	}
	return slices.DeleteFunc(raw, func(s sprint) bool { return s.ID <= 0 || !strings.EqualFold(s.State, "active") }), nil
}

func (p provider) boardConfig(ctx context.Context, token, siteID string, boardID int) boardConfiguration {
	out := boardConfiguration{EstimationFieldID: "customfield_10016"}
	var cfg struct {
		ColumnConfig struct {
			Columns []struct {
				Name     string `json:"name"`
				Statuses []struct {
					ID string `json:"id"`
				} `json:"statuses"`
			} `json:"columns"`
		} `json:"columnConfig"`
		Estimation struct {
			Field struct {
				FieldID string `json:"fieldId"`
			} `json:"field"`
		} `json:"estimation"`
	}
	path := fmt.Sprintf("/rest/agile/1.0/board/%d/configuration", boardID)
	if err := p.getJiraJSON(ctx, token, siteID, path, &cfg); err != nil {
		return out
	}
	if cfg.Estimation.Field.FieldID != "" {
		out.EstimationFieldID = cfg.Estimation.Field.FieldID
	}
	for _, col := range cfg.ColumnConfig.Columns {
		if col.Name == "" {
			continue
		}
		var ids []string
		for _, st := range col.Statuses {
			if st.ID != "" {
				ids = append(ids, st.ID)
			}
		}
		out.Columns = append(out.Columns, boardColumnConfig{Name: col.Name, StatusIDs: ids})
	}
	return out
}

func (p provider) boardEstimationField(ctx context.Context, token, siteID string, boardID int) string {
	return p.boardConfig(ctx, token, siteID, boardID).EstimationFieldID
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

func isEpicIssue(fields map[string]any) bool {
	it, ok := fields["issuetype"].(map[string]any)
	if !ok {
		return false
	}
	if level, ok := it["hierarchyLevel"].(float64); ok && level == 1 {
		return true
	}
	name, _ := it["name"].(string)
	return strings.EqualFold(strings.TrimSpace(name), "epic")
}

func (p provider) sprintBoardCards(ctx context.Context, token string, q sprintQuery) ([]boardCard, []boardColumnConfig, error) {
	var cfg boardConfiguration
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		cfg = p.boardConfig(ctx, token, q.siteID, q.boardID)
	}()

	type rawIssue struct {
		Key    string         `json:"key"`
		Fields map[string]any `json:"fields"`
	}
	var rawIssues []rawIssue
	startAt := 0
	for {
		params := url.Values{
			"jql":     {"project = " + q.projectID},
			"startAt": {strconv.Itoa(startAt)},
		}
		path := fmt.Sprintf("/rest/agile/1.0/board/%d/sprint/%d/issue?%s", q.boardID, q.sprintID, params.Encode())
		var page struct {
			Total  int        `json:"total"`
			Issues []rawIssue `json:"issues"`
		}
		if err := p.getJiraJSON(ctx, token, q.siteID, path, &page); err != nil {
			wg.Wait()
			return nil, nil, err
		}
		rawIssues = append(rawIssues, page.Issues...)
		startAt += len(page.Issues)
		if len(page.Issues) == 0 || page.Total == 0 || startAt >= page.Total {
			break
		}
	}
	wg.Wait()
	pointsField := cfg.EstimationFieldID
	var cards []boardCard
	for _, issue := range rawIssues {
		if issue.Key == "" {
			continue
		}
		if id := nestedString(issue.Fields, "project", "id"); id != "" && id != q.projectID {
			continue
		}
		if isEpicIssue(issue.Fields) {
			continue
		}
		summary, _ := issue.Fields["summary"].(string)
		status := nestedString(issue.Fields, "status", "name")
		statusID := nestedString(issue.Fields, "status", "id")
		if status == "" {
			status = "未分類"
		}
		assignee := nestedString(issue.Fields, "assignee", "displayName")
		assigneeID := nestedString(issue.Fields, "assignee", "accountId")
		if assignee == "" {
			assignee = "未指派"
		}
		points := ""
		if num, ok := issue.Fields[pointsField].(float64); ok {
			points = strconv.FormatFloat(num, 'f', -1, 64)
		}
		epicKey, epicLabel := extractEpic(issue.Fields, "")
		cards = append(cards, boardCard{
			Key:        issue.Key,
			Summary:    summary,
			TypeBadge:  makeIssueTypeBadge(nestedString(issue.Fields, "issuetype", "name")),
			Status:     status,
			StatusID:   statusID,
			Assignee:   assignee,
			AssigneeID: assigneeID,
			EpicKey:    epicKey,
			Epic:       epicLabel,
			Points:     points,
			URL:        jiraURL(q.siteURL, "/browse/"+url.PathEscape(issue.Key)),
		})
	}
	return cards, cfg.Columns, nil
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
		Message       string            `json:"message"`
		ErrorMessages []string          `json:"errorMessages"`
		Errors        map[string]string `json:"errors"`
	}
	var parts []string
	if json.NewDecoder(resp.Body).Decode(&body) == nil {
		if body.Message != "" {
			parts = append(parts, body.Message)
		}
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

func (p provider) doJiraJSON(ctx context.Context, method, token, siteID, path string, body, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	u := fmt.Sprintf("%s/%s%s", strings.TrimRight(p.jiraBaseURL, "/"), url.PathEscape(siteID), path)
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		return parseJiraError(resp)
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (p provider) putJiraJSON(ctx context.Context, token, siteID, path string, body any) error {
	return p.doJiraJSON(ctx, http.MethodPut, token, siteID, path, body, nil)
}

func (p provider) postJiraJSON(ctx context.Context, token, siteID, path string, body, out any) error {
	return p.doJiraJSON(ctx, http.MethodPost, token, siteID, path, body, out)
}

func (p provider) deleteJira(ctx context.Context, token, siteID, path string) error {
	u := fmt.Sprintf("%s/%s%s", strings.TrimRight(p.jiraBaseURL, "/"), url.PathEscape(siteID), path)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return parseJiraError(resp)
	}
	return nil
}

func (p provider) issueLinkTypes(ctx context.Context, token, siteID string) ([]linkDirectionOption, error) {
	var res struct {
		IssueLinkTypes []issueLinkType `json:"issueLinkTypes"`
	}
	if err := p.getJiraJSON(ctx, token, siteID, "/rest/api/3/issueLinkType", &res); err != nil {
		return nil, err
	}
	var opts []linkDirectionOption
	for _, lt := range res.IssueLinkTypes {
		if lt.Name == "" {
			continue
		}
		if lt.Outward != "" {
			opts = append(opts, linkDirectionOption{
				Value: "outward|" + lt.Name,
				Label: lt.Outward,
			})
		}
		if lt.Inward != "" && !strings.EqualFold(lt.Inward, lt.Outward) {
			opts = append(opts, linkDirectionOption{
				Value: "inward|" + lt.Name,
				Label: lt.Inward,
			})
		}
	}
	return opts, nil
}

func (p provider) createIssueLink(ctx context.Context, token, siteID, currentKey, targetKey, direction, typeName string) error {
	body := map[string]any{
		"type": map[string]string{"name": typeName},
	}
	if direction == "inward" {
		body["inwardIssue"] = map[string]string{"key": currentKey}
		body["outwardIssue"] = map[string]string{"key": targetKey}
	} else {
		body["outwardIssue"] = map[string]string{"key": currentKey}
		body["inwardIssue"] = map[string]string{"key": targetKey}
	}
	return p.postJiraJSON(ctx, token, siteID, "/rest/api/3/issueLink", body, nil)
}

func (p provider) deleteIssueLink(ctx context.Context, token, siteID, linkID string) error {
	path := fmt.Sprintf("/rest/api/3/issueLink/%s", url.PathEscape(linkID))
	return p.deleteJira(ctx, token, siteID, path)
}

func (p provider) suggestLabels(ctx context.Context, token, siteID, query string) ([]string, error) {
	q := strings.TrimSpace(query)
	params := url.Values{
		"fieldName":  {"labels"},
		"fieldValue": {q},
	}
	var sug struct {
		Results []struct {
			Value string `json:"value"`
		} `json:"results"`
	}
	if err := p.getJiraJSON(ctx, token, siteID, "/rest/api/3/jql/autocompletedata/suggestions?"+params.Encode(), &sug); err == nil && len(sug.Results) > 0 {
		out := make([]string, 0, len(sug.Results))
		for _, item := range sug.Results {
			v := strings.TrimSpace(item.Value)
			if v != "" && !slices.Contains(out, v) {
				out = append(out, v)
			}
		}
		if len(out) > 0 {
			return out, nil
		}
	}
	var all struct {
		Values []string `json:"values"`
	}
	if err := p.getJiraJSON(ctx, token, siteID, "/rest/api/3/label?maxResults=200", &all); err != nil {
		return nil, err
	}
	ql := strings.ToLower(q)
	var out []string
	for _, lbl := range all.Values {
		lbl = strings.TrimSpace(lbl)
		if lbl == "" {
			continue
		}
		if ql == "" || strings.Contains(strings.ToLower(lbl), ql) {
			out = append(out, lbl)
			if len(out) >= 30 {
				break
			}
		}
	}
	return out, nil
}

func (p provider) editFields(ctx context.Context, token, siteID, issueKey string) (map[string]editFieldMeta, error) {
	var res struct {
		Fields map[string]editFieldMeta `json:"fields"`
	}
	path := fmt.Sprintf("/rest/api/3/issue/%s/editmeta", url.PathEscape(issueKey))
	if err := p.getJiraJSON(ctx, token, siteID, path, &res); err != nil {
		return nil, err
	}
	return res.Fields, nil
}

func (p provider) updateIssue(ctx context.Context, token, siteID, issueKey string, fields map[string]any) error {
	path := fmt.Sprintf("/rest/api/3/issue/%s", url.PathEscape(issueKey))
	return p.putJiraJSON(ctx, token, siteID, path, map[string]any{"fields": fields})
}

func (p provider) issueTransitions(ctx context.Context, token, siteID, issueKey string) ([]issueTransition, error) {
	var res struct {
		Transitions []struct {
			ID        string `json:"id"`
			Name      string `json:"name"`
			HasScreen bool   `json:"hasScreen"`
			To        struct {
				Name string `json:"name"`
			} `json:"to"`
			Fields map[string]struct {
				Name            string `json:"name"`
				Required        bool   `json:"required"`
				HasDefaultValue bool   `json:"hasDefaultValue"`
			} `json:"fields"`
		} `json:"transitions"`
	}
	path := fmt.Sprintf("/rest/api/3/issue/%s/transitions?expand=transitions.fields", url.PathEscape(issueKey))
	if err := p.getJiraJSON(ctx, token, siteID, path, &res); err != nil {
		return nil, err
	}
	var out []issueTransition
	for _, t := range res.Transitions {
		if t.ID == "" {
			continue
		}
		var reqFields []string
		for fid, f := range t.Fields {
			if f.Required && !f.HasDefaultValue {
				label := f.Name
				if label == "" {
					label = fid
				}
				reqFields = append(reqFields, label)
			}
		}
		slices.Sort(reqFields)
		out = append(out, issueTransition{
			ID:             t.ID,
			Name:           t.Name,
			ToStatus:       t.To.Name,
			NeedsScreen:    t.HasScreen || len(reqFields) > 0,
			RequiredFields: reqFields,
		})
	}
	return out, nil
}

func (p provider) transitionIssue(ctx context.Context, token, siteID, issueKey, transitionID string) error {
	path := fmt.Sprintf("/rest/api/3/issue/%s/transitions", url.PathEscape(issueKey))
	return p.postJiraJSON(ctx, token, siteID, path, map[string]any{
		"transition": map[string]string{"id": transitionID},
	}, nil)
}

func (p provider) addIssueToSprint(ctx context.Context, token, siteID string, sprintID int, issueKey string) error {
	path := fmt.Sprintf("/rest/agile/1.0/sprint/%d/issue", sprintID)
	return p.postJiraJSON(ctx, token, siteID, path, map[string]any{
		"issues": []string{issueKey},
	}, nil)
}

func (p provider) clearIssueSprints(ctx context.Context, token, siteID, issueKey, sprintFieldID string) error {
	if sprintFieldID == "" {
		sprintFieldID = "customfield_10020"
	}
	err := p.updateIssue(ctx, token, siteID, issueKey, map[string]any{
		sprintFieldID: nil,
	})
	if err == nil {
		return nil
	}
	if backlogErr := p.postJiraJSON(ctx, token, siteID, "/rest/agile/1.0/backlog/issue", map[string]any{
		"issues": []string{issueKey},
	}, nil); backlogErr == nil {
		return nil
	}
	return err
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

func (p provider) priorities(ctx context.Context, token, siteID string) ([]fieldOption, error) {
	var opts []fieldOption
	if err := p.getJiraJSON(ctx, token, siteID, "/rest/api/3/priority", &opts); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(opts, func(o fieldOption) bool { return o.ID == "" || o.Name == "" }), nil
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
	var created createdIssue
	if err := p.postJiraJSON(ctx, token, siteID, "/rest/api/3/issue", map[string]any{"fields": fields}, &created); err != nil {
		return createdIssue{}, err
	}
	if created.Key == "" {
		return createdIssue{}, errors.New("missing created issue key")
	}
	return created, nil
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func isSpaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func findTopLevelOrderBy(jql string) int {
	var quote byte
	depth := 0
	for i := 0; i < len(jql); i++ {
		ch := jql[i]
		if quote != 0 {
			if ch == '\\' && i+1 < len(jql) {
				i++
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		switch ch {
		case '"', '\'':
			quote = ch
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		default:
			if depth != 0 || (i > 0 && isIdentChar(jql[i-1])) {
				continue
			}
			if i+5 <= len(jql) && strings.EqualFold(jql[i:i+5], "ORDER") {
				j := i + 5
				if j < len(jql) && isSpaceByte(jql[j]) {
					for j < len(jql) && isSpaceByte(jql[j]) {
						j++
					}
					if j+2 <= len(jql) && strings.EqualFold(jql[j:j+2], "BY") && (j+2 == len(jql) || !isIdentChar(jql[j+2])) {
						return i
					}
				}
			}
		}
	}
	return -1
}

func scopeJQLToProject(projectID, rawJQL string) string {
	trimmed := strings.TrimSpace(rawJQL)
	if trimmed == "" {
		return "project = " + projectID
	}
	idx := findTopLevelOrderBy(trimmed)
	if idx < 0 {
		return fmt.Sprintf("project = %s AND (%s)", projectID, trimmed)
	}
	filterPart := strings.TrimSpace(trimmed[:idx])
	orderPart := strings.TrimSpace(trimmed[idx:])
	if filterPart == "" {
		return fmt.Sprintf("project = %s %s", projectID, orderPart)
	}
	return fmt.Sprintf("project = %s AND (%s) %s", projectID, filterPart, orderPart)
}

func sortIssueSprintsDesc(sprints []issueSprint) {
	slices.SortStableFunc(sprints, func(a, b issueSprint) int {
		if a.ID != b.ID {
			if a.ID > b.ID {
				return -1
			}
			return 1
		}
		return strings.Compare(b.Name, a.Name)
	})
}

func extractSprints(raw any) []issueSprint {
	var out []issueSprint
	addOne := func(m map[string]any) {
		name, _ := m["name"].(string)
		if name == "" {
			return
		}
		var id int
		if f, ok := m["id"].(float64); ok {
			id = int(f)
		}
		state, _ := m["state"].(string)
		out = append(out, issueSprint{ID: id, Name: name, State: state})
	}
	switch v := raw.(type) {
	case []any:
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				addOne(m)
			}
		}
	case map[string]any:
		addOne(v)
	}
	sortIssueSprintsDesc(out)
	return out
}

func extractSprintName(raw any) string {
	switch v := raw.(type) {
	case []any:
		var last string
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			name, _ := m["name"].(string)
			if name == "" {
				continue
			}
			if state, _ := m["state"].(string); strings.EqualFold(state, "active") {
				return name
			}
			last = name
		}
		if last != "" {
			return last
		}
	case map[string]any:
		if name, _ := v["name"].(string); name != "" {
			return name
		}
	}
	return "未排入"
}

func (p provider) myFilters(ctx context.Context, token, siteID string) ([]savedFilter, error) {
	var filters []savedFilter
	if err := p.getJiraJSON(ctx, token, siteID, "/rest/api/3/filter/my?includeFavourites=true", &filters); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(filters, func(f savedFilter) bool { return f.ID == "" }), nil
}

func (p provider) filterByID(ctx context.Context, token, siteID, filterID string) (savedFilter, error) {
	var f savedFilter
	path := fmt.Sprintf("/rest/api/3/filter/%s", url.PathEscape(filterID))
	if err := p.getJiraJSON(ctx, token, siteID, path, &f); err != nil {
		return savedFilter{}, err
	}
	if f.ID == "" {
		return savedFilter{}, errors.New("missing filter id")
	}
	return f, nil
}

func extractEpic(fields map[string]any, epicLinkField string) (string, string) {
	if m, ok := fields["epic"].(map[string]any); ok {
		key, _ := m["key"].(string)
		name, _ := m["name"].(string)
		if name == "" {
			name, _ = m["summary"].(string)
		}
		if key != "" || name != "" {
			return key, formatEpicLabel(key, name)
		}
	}
	if p, ok := fields["parent"].(map[string]any); ok {
		key, _ := p["key"].(string)
		var summary string
		if pf, ok := p["fields"].(map[string]any); ok {
			summary, _ = pf["summary"].(string)
		}
		if key != "" || summary != "" {
			return key, formatEpicLabel(key, summary)
		}
	}
	if epicLinkField != "" {
		if key, ok := fields[epicLinkField].(string); ok && strings.TrimSpace(key) != "" {
			key = strings.TrimSpace(key)
			return key, key
		}
	}
	return "", ""
}

func (p provider) agileFieldIDs(ctx context.Context, token, siteID string) (sprintField, epicLinkField string) {
	sprintField = "customfield_10020"
	var fields []struct {
		ID     string `json:"id"`
		Schema struct {
			Custom string `json:"custom"`
		} `json:"schema"`
	}
	if err := p.getJiraJSON(ctx, token, siteID, "/rest/api/3/field", &fields); err == nil {
		for _, f := range fields {
			if f.ID == "" {
				continue
			}
			switch f.Schema.Custom {
			case "com.pyxis.greenhopper.jira:gh-sprint":
				sprintField = f.ID
			case "com.pyxis.greenhopper.jira:gh-epic-link":
				epicLinkField = f.ID
			}
		}
	}
	return sprintField, epicLinkField
}

func (p provider) projectEpics(ctx context.Context, token, siteID, projectID string) ([]epicOption, error) {
	body := map[string]any{
		"jql":        fmt.Sprintf("project = %s AND issuetype = Epic ORDER BY updated DESC", projectID),
		"maxResults": 100,
		"fields":     []string{"summary"},
	}
	var res struct {
		Issues []struct {
			Key    string         `json:"key"`
			Fields map[string]any `json:"fields"`
		} `json:"issues"`
	}
	if err := p.postJiraJSON(ctx, token, siteID, "/rest/api/3/search/jql", body, &res); err != nil {
		return nil, err
	}
	out := make([]epicOption, 0, len(res.Issues))
	for _, issue := range res.Issues {
		if issue.Key == "" {
			continue
		}
		summary, _ := issue.Fields["summary"].(string)
		out = append(out, epicOption{Key: issue.Key, Summary: summary})
	}
	return out, nil
}

func (p provider) searchIssues(ctx context.Context, token string, req searchRequest) (searchPage, error) {
	sprintField, epicLinkField := p.agileFieldIDs(ctx, token, req.siteID)
	reqFields := []string{"summary", "status", "assignee", "project", "parent", "updated", "issuetype", sprintField}
	if epicLinkField != "" {
		reqFields = append(reqFields, epicLinkField)
	}
	body := map[string]any{
		"jql":        scopeJQLToProject(req.projectID, req.rawJQL),
		"maxResults": searchBatchSize,
		"fields":     reqFields,
	}
	if req.nextPageToken != "" {
		body["nextPageToken"] = req.nextPageToken
	}
	var res struct {
		IsLast        *bool  `json:"isLast"`
		NextPageToken string `json:"nextPageToken"`
		Issues        []struct {
			Key    string         `json:"key"`
			Fields map[string]any `json:"fields"`
		} `json:"issues"`
	}
	if err := p.postJiraJSON(ctx, token, req.siteID, "/rest/api/3/search/jql", body, &res); err != nil {
		return searchPage{}, err
	}
	var rows []searchRow
	for _, issue := range res.Issues {
		if issue.Key == "" {
			continue
		}
		if id := nestedString(issue.Fields, "project", "id"); id != "" && id != req.projectID {
			continue
		}
		rows = append(rows, extractSearchRow(issue.Fields, issue.Key, req.siteURL, sprintField, epicLinkField))
	}
	isLast := res.NextPageToken == ""
	if res.IsLast != nil {
		isLast = *res.IsLast || res.NextPageToken == ""
	}
	return searchPage{
		Rows:          rows,
		NextPageToken: res.NextPageToken,
		IsLast:        isLast,
	}, nil
}

func extractADFText(raw any) (string, bool) {
	if raw == nil {
		return "", false
	}
	if s, ok := raw.(string); ok {
		return strings.TrimSpace(s), false
	}
	var lines []string
	rich := false
	var walk func(node any, prefix string) string
	joinChildren := func(m map[string]any, prefix string) string {
		var buf strings.Builder
		if content, ok := m["content"].([]any); ok {
			for _, child := range content {
				buf.WriteString(walk(child, prefix))
			}
		}
		return buf.String()
	}
	walk = func(node any, prefix string) string {
		m, ok := node.(map[string]any)
		if !ok {
			return ""
		}
		nodeType, _ := m["type"].(string)
		if marks, ok := m["marks"].([]any); ok && len(marks) > 0 {
			rich = true
		}
		switch nodeType {
		case "text":
			t, _ := m["text"].(string)
			return t
		case "hardBreak":
			return "\n"
		case "mention":
			rich = true
			if text := nestedString(m, "attrs", "text"); text != "" {
				return text
			}
			return "@user"
		case "inlineCard":
			rich = true
			return nestedString(m, "attrs", "url")
		case "emoji":
			rich = true
			return nestedString(m, "attrs", "text")
		case "doc", "listItem":
			joinChildren(m, prefix)
		case "paragraph":
			lines = append(lines, prefix+joinChildren(m, ""))
		case "heading":
			rich = true
			lines = append(lines, "# "+joinChildren(m, ""))
		case "bulletList":
			rich = true
			joinChildren(m, "- ")
		case "orderedList":
			rich = true
			if content, ok := m["content"].([]any); ok {
				for i, child := range content {
					walk(child, fmt.Sprintf("%d. ", i+1))
				}
			}
		case "codeBlock":
			rich = true
			if s := joinChildren(m, ""); s != "" {
				lines = append(lines, "```\n"+s+"\n```")
			}
		case "blockquote", "panel":
			rich = true
			if s := joinChildren(m, ""); s != "" {
				lines = append(lines, "> "+s)
			}
		case "table":
			rich = true
			lines = append(lines, "[表格內容]")
			joinChildren(m, "")
		case "mediaSingle", "media":
			rich = true
			lines = append(lines, "[媒體／附件]")
		case "rule":
			rich = true
			lines = append(lines, "---")
		default:
			return joinChildren(m, prefix)
		}
		return ""
	}
	walk(raw, "")
	return strings.TrimSpace(strings.Join(lines, "\n")), rich
}

func formatJiraUpdated(raw any) (display, sortKey string) {
	s, ok := raw.(string)
	if !ok {
		return "", ""
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", ""
	}
	for _, layout := range []string{
		"2006-01-02T15:04:05.999999999-0700",
		"2006-01-02T15:04:05-0700",
		time.RFC3339Nano,
		time.RFC3339,
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Local().Format("2006-01-02 15:04"), t.UTC().Format(time.RFC3339Nano)
		}
	}
	return s, s
}

func extractSearchRow(fields map[string]any, key, siteURL, sprintField, epicLinkField string) searchRow {
	summary, _ := fields["summary"].(string)
	status := nestedString(fields, "status", "name")
	if status == "" {
		status = "未分類"
	}
	assignee := nestedString(fields, "assignee", "displayName")
	assigneeID := nestedString(fields, "assignee", "accountId")
	if assignee == "" {
		assignee = "未指派"
	}
	epicKey, epicLabel := extractEpic(fields, epicLinkField)
	updated, updatedSort := formatJiraUpdated(fields["updated"])
	return searchRow{
		Key:         key,
		Summary:     summary,
		TypeBadge:   makeIssueTypeBadge(nestedString(fields, "issuetype", "name")),
		Status:      status,
		Assignee:    assignee,
		AssigneeID:  assigneeID,
		EpicKey:     epicKey,
		Epic:        epicLabel,
		Sprint:      extractSprintName(fields[sprintField]),
		Updated:     updated,
		UpdatedSort: updatedSort,
		URL:         jiraURL(siteURL, "/browse/"+url.PathEscape(key)),
	}
}

func extractLabels(raw any) []string {
	items, ok := raw.([]any)
	if !ok || len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok {
			s = strings.TrimSpace(s)
			if s != "" && !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
	}
	return out
}

func extractIssueLinks(raw any, siteURL string) []issueLink {
	items, ok := raw.([]any)
	if !ok || len(items) == 0 {
		return nil
	}
	var out []issueLink
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id, _ := m["id"].(string)
		typeName := nestedString(m, "type", "name")
		var dir, rel string
		var target map[string]any
		if ow, ok := m["outwardIssue"].(map[string]any); ok {
			dir = "outward"
			rel = nestedString(m, "type", "outward")
			target = ow
		} else if iw, ok := m["inwardIssue"].(map[string]any); ok {
			dir = "inward"
			rel = nestedString(m, "type", "inward")
			target = iw
		}
		if target == nil {
			continue
		}
		targetKey, _ := target["key"].(string)
		if targetKey == "" {
			continue
		}
		if rel == "" {
			rel = typeName
		}
		var targetSummary, targetStatus, targetAssignee, targetTypeName string
		if tf, ok := target["fields"].(map[string]any); ok {
			targetSummary, _ = tf["summary"].(string)
			targetStatus = nestedString(tf, "status", "name")
			targetAssignee = nestedString(tf, "assignee", "displayName")
			targetTypeName = nestedString(tf, "issuetype", "name")
		}
		optVal := dir + "|" + typeName
		if dir == "inward" && strings.EqualFold(nestedString(m, "type", "inward"), nestedString(m, "type", "outward")) {
			optVal = "outward|" + typeName
		}
		out = append(out, issueLink{
			ID:              id,
			TypeName:        typeName,
			Direction:       dir,
			Relation:        rel,
			OptionValue:     optVal,
			TargetKey:       targetKey,
			TargetSummary:   targetSummary,
			TargetTypeBadge: makeIssueTypeBadge(targetTypeName),
			TargetStatus:    targetStatus,
			TargetAssignee:  targetAssignee,
			TargetURL:       jiraURL(siteURL, "/browse/"+url.PathEscape(targetKey)),
		})
	}
	return out
}

func (p provider) populateLinkedAssignees(ctx context.Context, token, siteID string, links []issueLink) {
	var missing []string
	for _, l := range links {
		if l.TargetKey != "" && l.TargetAssignee == "" && !slices.Contains(missing, l.TargetKey) {
			missing = append(missing, l.TargetKey)
		}
	}
	if len(missing) == 0 {
		return
	}
	quoted := make([]string, len(missing))
	for i, k := range missing {
		quoted[i] = strconv.Quote(k)
	}
	body := map[string]any{
		"jql":        "key in (" + strings.Join(quoted, ",") + ")",
		"maxResults": len(missing),
		"fields":     []string{"assignee"},
	}
	var res struct {
		Issues []struct {
			Key    string         `json:"key"`
			Fields map[string]any `json:"fields"`
		} `json:"issues"`
	}
	if err := p.postJiraJSON(ctx, token, siteID, "/rest/api/3/search/jql", body, &res); err != nil {
		return
	}
	byKey := make(map[string]string, len(res.Issues))
	for _, iss := range res.Issues {
		if iss.Key == "" {
			continue
		}
		name := nestedString(iss.Fields, "assignee", "displayName")
		if name == "" {
			name = "未指派"
		}
		byKey[iss.Key] = name
	}
	for i := range links {
		if links[i].TargetAssignee == "" {
			if name, ok := byKey[links[i].TargetKey]; ok {
				links[i].TargetAssignee = name
			}
		}
	}
}

func (p provider) epicChildIssues(ctx context.Context, token, siteID, siteURL, projectID, epicKey, epicLinkField string) []epicChildIssue {
	queryChildren := func(jql string) ([]epicChildIssue, error) {
		body := map[string]any{
			"jql":        jql,
			"maxResults": 100,
			"fields":     []string{"summary", "status", "assignee", "issuetype", "updated"},
		}
		var res struct {
			Issues []struct {
				Key    string         `json:"key"`
				Fields map[string]any `json:"fields"`
			} `json:"issues"`
		}
		if err := p.postJiraJSON(ctx, token, siteID, "/rest/api/3/search/jql", body, &res); err != nil {
			return nil, err
		}
		out := make([]epicChildIssue, 0, len(res.Issues))
		for _, iss := range res.Issues {
			if iss.Key == "" {
				continue
			}
			summary, _ := iss.Fields["summary"].(string)
			status := nestedString(iss.Fields, "status", "name")
			assignee := nestedString(iss.Fields, "assignee", "displayName")
			if assignee == "" {
				assignee = "未指派"
			}
			updated, _ := formatJiraUpdated(iss.Fields["updated"])
			out = append(out, epicChildIssue{
				Key:       iss.Key,
				Summary:   summary,
				TypeBadge: makeIssueTypeBadge(nestedString(iss.Fields, "issuetype", "name")),
				Status:    status,
				Assignee:  assignee,
				Updated:   updated,
				URL:       jiraURL(siteURL, "/browse/"+url.PathEscape(iss.Key)),
			})
		}
		return out, nil
	}
	items, err := queryChildren(fmt.Sprintf(`project = %s AND parent = %q ORDER BY created ASC`, projectID, epicKey))
	if (err != nil || len(items) == 0) && epicLinkField != "" {
		if fallback, fbErr := queryChildren(fmt.Sprintf(`project = %s AND "Epic Link" = %q ORDER BY created ASC`, projectID, epicKey)); fbErr == nil && len(fallback) > 0 {
			return fallback
		}
	}
	return items
}

func (p provider) issueDetail(ctx context.Context, token string, q issueDetailQuery) (issueDetail, error) {
	var res struct {
		Key    string         `json:"key"`
		Fields map[string]any `json:"fields"`
	}
	path := fmt.Sprintf("/rest/api/3/issue/%s", url.PathEscape(q.issueKey))
	if err := p.getJiraJSON(ctx, token, q.siteID, path, &res); err != nil {
		return issueDetail{}, err
	}
	if nestedString(res.Fields, "project", "id") != q.projectID {
		return issueDetail{}, errCrossProjectIssue
	}
	key := res.Key
	if key == "" {
		key = q.issueKey
	}
	var sprintField, epicLinkField string
	pointsField := "customfield_10016"
	var metaWG sync.WaitGroup
	metaWG.Add(1)
	go func() {
		defer metaWG.Done()
		sprintField, epicLinkField = p.agileFieldIDs(ctx, token, q.siteID)
	}()
	if q.boardID > 0 {
		metaWG.Add(1)
		go func() {
			defer metaWG.Done()
			pointsField = p.boardEstimationField(ctx, token, q.siteID, q.boardID)
		}()
	}
	metaWG.Wait()

	base := extractSearchRow(res.Fields, key, q.siteURL, sprintField, epicLinkField)
	priority := nestedString(res.Fields, "priority", "name")
	if priority == "" {
		priority = "未設定"
	}
	points := ""
	if num, ok := res.Fields[pointsField].(float64); ok {
		points = strconv.FormatFloat(num, 'f', -1, 64)
	}
	desc, rich := extractADFText(res.Fields["description"])
	links := extractIssueLinks(res.Fields["issuelinks"], q.siteURL)
	epicIssue := isEpicIssue(res.Fields)
	var epicChildren []epicChildIssue
	var subWG sync.WaitGroup
	if len(links) > 0 {
		subWG.Add(1)
		go func() {
			defer subWG.Done()
			p.populateLinkedAssignees(ctx, token, q.siteID, links)
		}()
	}
	if epicIssue {
		subWG.Add(1)
		go func() {
			defer subWG.Done()
			epicChildren = p.epicChildIssues(ctx, token, q.siteID, q.siteURL, q.projectID, key, epicLinkField)
		}()
	}
	subWG.Wait()
	return issueDetail{
		Key:           base.Key,
		Summary:       base.Summary,
		TypeBadge:     base.TypeBadge,
		IsEpic:        epicIssue,
		Status:        base.Status,
		Assignee:      base.Assignee,
		AssigneeID:    nestedString(res.Fields, "assignee", "accountId"),
		EpicKey:       base.EpicKey,
		Epic:          base.Epic,
		Priority:      priority,
		PriorityID:    nestedString(res.Fields, "priority", "id"),
		Points:        points,
		PointsFieldID: pointsField,
		Sprint:        base.Sprint,
		SprintFieldID: sprintField,
		Sprints:       extractSprints(res.Fields[sprintField]),
		Description:   desc,
		HasRichFormat: rich,
		Labels:        extractLabels(res.Fields["labels"]),
		EpicChildren:  epicChildren,
		Links:         links,
		URL:           base.URL,
	}, nil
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
