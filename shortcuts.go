package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

type queryShortcut struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Type      string    `json:"type"`
	FilterID  string    `json:"filter_id,omitempty"`
	JQL       string    `json:"jql,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

type shortcutStore struct {
	mu      sync.Mutex
	dataDir string
}

func newUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func isValidUUID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				return false
			}
		}
	}
	return true
}

func isSafePathSegment(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, `/\:*?"<>|`)
}

func shortcutDirPath(dataDir, accountID, siteID, projectID string) string {
	sum := sha256.Sum256([]byte(accountID))
	return filepath.Join(dataDir, "accounts", hex.EncodeToString(sum[:]), "sites", siteID, "projects", projectID, "shortcuts")
}

func writeJSONAtomic(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "shortcut-*.tmp")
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

func (ss *shortcutStore) filePath(accountID, siteID, projectID, id string) (string, error) {
	if ss.dataDir == "" || accountID == "" || !isSafePathSegment(siteID) || !isSafePathSegment(projectID) || !isValidUUID(id) {
		return "", errors.New("invalid shortcut path")
	}
	return filepath.Join(shortcutDirPath(ss.dataDir, accountID, siteID, projectID), id+".json"), nil
}

func (ss *shortcutStore) list(accountID, siteID, projectID string) ([]queryShortcut, error) {
	if ss.dataDir == "" || accountID == "" || !isSafePathSegment(siteID) || !isSafePathSegment(projectID) {
		return nil, nil
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	dir := shortcutDirPath(ss.dataDir, accountID, siteID, projectID)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []queryShortcut
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var sc queryShortcut
		if json.Unmarshal(raw, &sc) == nil && isValidUUID(sc.ID) {
			out = append(out, sc)
		}
	}
	slices.SortFunc(out, func(a, b queryShortcut) int {
		if a.CreatedAt.Before(b.CreatedAt) {
			return -1
		}
		if a.CreatedAt.After(b.CreatedAt) {
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

func (ss *shortcutStore) get(accountID, siteID, projectID, id string) (queryShortcut, error) {
	p, err := ss.filePath(accountID, siteID, projectID, id)
	if err != nil {
		return queryShortcut{}, err
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	raw, err := os.ReadFile(p)
	if err != nil {
		return queryShortcut{}, err
	}
	var sc queryShortcut
	if err := json.Unmarshal(raw, &sc); err != nil {
		return queryShortcut{}, err
	}
	return sc, nil
}

func (ss *shortcutStore) create(accountID, siteID, projectID string, sc queryShortcut) (queryShortcut, error) {
	if ss.dataDir == "" || accountID == "" || !isSafePathSegment(siteID) || !isSafePathSegment(projectID) {
		return queryShortcut{}, errors.New("invalid shortcut scope")
	}
	id, err := newUUID()
	if err != nil {
		return queryShortcut{}, err
	}
	sc.ID = id
	sc.CreatedAt = time.Now().UTC()
	p, err := ss.filePath(accountID, siteID, projectID, sc.ID)
	if err != nil {
		return queryShortcut{}, err
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if err := writeJSONAtomic(p, sc); err != nil {
		return queryShortcut{}, err
	}
	return sc, nil
}

func (ss *shortcutStore) update(accountID, siteID, projectID, id, name, jql string) (queryShortcut, error) {
	p, err := ss.filePath(accountID, siteID, projectID, id)
	if err != nil {
		return queryShortcut{}, err
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	raw, err := os.ReadFile(p)
	if err != nil {
		return queryShortcut{}, err
	}
	var sc queryShortcut
	if err := json.Unmarshal(raw, &sc); err != nil {
		return queryShortcut{}, err
	}
	sc.Name = name
	if sc.Type == searchModeJQL {
		sc.JQL = jql
	}
	if err := writeJSONAtomic(p, sc); err != nil {
		return queryShortcut{}, err
	}
	return sc, nil
}
