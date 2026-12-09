package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
)

type accountPrefs struct {
	LastSiteID string               `json:"last_site_id,omitempty"`
	Sites      map[string]sitePrefs `json:"sites,omitempty"`
}

type sitePrefs struct {
	LastProjectID string         `json:"last_project_id,omitempty"`
	Boards        map[string]int `json:"boards,omitempty"`
}

type prefStore struct {
	mu      sync.Mutex
	dataDir string
}

func accountDirPath(dataDir, accountID string) string {
	sum := sha256.Sum256([]byte(accountID))
	return filepath.Join(dataDir, "accounts", hex.EncodeToString(sum[:]))
}

func writeJSONAtomic(path, tmpPattern string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), tmpPattern)
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return nil
}

func (ps *prefStore) path(accountID string) string {
	return filepath.Join(accountDirPath(ps.dataDir, accountID), "preferences.json")
}

func (ps *prefStore) load(accountID string) (accountPrefs, error) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.loadLocked(accountID)
}

func (ps *prefStore) loadLocked(accountID string) (accountPrefs, error) {
	if ps.dataDir == "" || accountID == "" {
		return accountPrefs{}, nil
	}
	raw, err := os.ReadFile(ps.path(accountID))
	if errors.Is(err, os.ErrNotExist) {
		return accountPrefs{}, nil
	}
	if err != nil {
		return accountPrefs{}, err
	}
	var prefs accountPrefs
	if err := json.Unmarshal(raw, &prefs); err != nil {
		return accountPrefs{}, err
	}
	return prefs, nil
}

func (ps *prefStore) update(accountID string, fn func(*accountPrefs)) error {
	if ps.dataDir == "" || accountID == "" {
		return nil
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	prefs, err := ps.loadLocked(accountID)
	if err != nil {
		return err
	}
	if prefs.Sites == nil {
		prefs.Sites = make(map[string]sitePrefs)
	}
	fn(&prefs)
	return writeJSONAtomic(ps.path(accountID), "preferences-*.tmp", prefs)
}

func (ps *prefStore) saveSite(accountID, siteID string) error {
	return ps.update(accountID, func(p *accountPrefs) {
		p.LastSiteID = siteID
	})
}

func (ps *prefStore) saveProject(accountID, siteID, projectID string) error {
	return ps.update(accountID, func(p *accountPrefs) {
		sp := p.Sites[siteID]
		sp.LastProjectID = projectID
		p.Sites[siteID] = sp
	})
}

func (ps *prefStore) saveBoard(accountID, siteID, projectID string, boardID int) error {
	return ps.update(accountID, func(p *accountPrefs) {
		sp := p.Sites[siteID]
		if sp.Boards == nil {
			sp.Boards = make(map[string]int)
		}
		sp.Boards[projectID] = boardID
		p.Sites[siteID] = sp
	})
}
