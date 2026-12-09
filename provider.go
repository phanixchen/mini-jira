package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"
)

const jiraScope = "read:jira-work"

type provider struct {
	clientID, secret       string
	tokenURL, resourcesURL string
	client                 *http.Client
}

type site struct {
	ID     string
	Name   string
	Scopes []string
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
	return session{token: result.AccessToken, sites: sites, expires: expires}, nil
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
