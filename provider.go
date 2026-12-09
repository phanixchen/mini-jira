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
const oauthScope = "read:me read:jira-work read:project:jira read:board-scope:jira-software"

type provider struct {
	clientID, secret       string
	tokenURL, resourcesURL string
	meURL, jiraBaseURL     string
	dataDir                string
	client                 *http.Client
}

type site struct {
	ID     string
	Name   string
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

func (p provider) projects(ctx context.Context, token, siteID string) ([]project, error) {
	var all []project
	startAt := 0
	for {
		u := fmt.Sprintf("%s/%s/rest/api/3/project/search?startAt=%d", strings.TrimRight(p.jiraBaseURL, "/"), url.PathEscape(siteID), startAt)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		var page struct {
			Values []project `json:"values"`
			IsLast *bool     `json:"isLast"`
		}
		if err := p.readJSON(req, &page); err != nil {
			return nil, err
		}
		for _, proj := range page.Values {
			if proj.ID != "" {
				all = append(all, proj)
			}
		}
		if page.IsLast == nil || *page.IsLast || len(page.Values) == 0 {
			break
		}
		startAt += len(page.Values)
	}
	return all, nil
}

func (p provider) boards(ctx context.Context, token, siteID, projectID string) ([]board, error) {
	var all []board
	startAt := 0
	for {
		q := url.Values{
			"type":           {"scrum"},
			"projectKeyOrId": {projectID},
			"startAt":        {strconv.Itoa(startAt)},
		}
		u := fmt.Sprintf("%s/%s/rest/agile/1.0/board?%s", strings.TrimRight(p.jiraBaseURL, "/"), url.PathEscape(siteID), q.Encode())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		var page struct {
			Values []board `json:"values"`
			IsLast *bool   `json:"isLast"`
		}
		if err := p.readJSON(req, &page); err != nil {
			return nil, err
		}
		for _, b := range page.Values {
			if b.ID > 0 && strings.EqualFold(b.Type, "scrum") {
				all = append(all, b)
			}
		}
		if page.IsLast == nil || *page.IsLast || len(page.Values) == 0 {
			break
		}
		startAt += len(page.Values)
	}
	return all, nil
}

func (p provider) readJSON(req *http.Request, out any) error {
	req.Header.Set("Accept", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Atlassian returned HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
