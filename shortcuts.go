package main

import (
	"crypto/rand"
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

var errEmptyShortcutJQL = errors.New("empty shortcut JQL")

type shortcutScope struct {
	accountID string
	siteID    string
	projectID string
}

func (s shortcutScope) valid(dataDir string) bool {
	return dataDir != "" && s.accountID != "" && isSafePathSegment(s.siteID) && isSafePathSegment(s.projectID)
}

func (s shortcutScope) dir(dataDir string) string {
	return filepath.Join(accountDirPath(dataDir, s.accountID), "sites", s.siteID, "projects", s.projectID, "shortcuts")
}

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

func (ss *shortcutStore) filePath(sc shortcutScope, id string) (string, error) {
	if !sc.valid(ss.dataDir) || !isValidUUID(id) {
		return "", os.ErrNotExist
	}
	return filepath.Join(sc.dir(ss.dataDir), id+".json"), nil
}

func readShortcutLocked(path string) (queryShortcut, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return queryShortcut{}, err
	}
	var sc queryShortcut
	if err := json.Unmarshal(raw, &sc); err != nil {
		return queryShortcut{}, err
	}
	return sc, nil
}

func (ss *shortcutStore) list(sc shortcutScope) ([]queryShortcut, error) {
	if !sc.valid(ss.dataDir) {
		return nil, nil
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	dir := sc.dir(ss.dataDir)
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
		item, err := readShortcutLocked(filepath.Join(dir, e.Name()))
		if err == nil && isValidUUID(item.ID) {
			out = append(out, item)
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

func (ss *shortcutStore) get(sc shortcutScope, id string) (queryShortcut, error) {
	p, err := ss.filePath(sc, id)
	if err != nil {
		return queryShortcut{}, err
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	return readShortcutLocked(p)
}

func (ss *shortcutStore) create(sc shortcutScope, item queryShortcut) (queryShortcut, error) {
	if !sc.valid(ss.dataDir) {
		return queryShortcut{}, errors.New("invalid shortcut scope")
	}
	id, err := newUUID()
	if err != nil {
		return queryShortcut{}, err
	}
	item.ID = id
	item.CreatedAt = time.Now().UTC()
	p, err := ss.filePath(sc, item.ID)
	if err != nil {
		return queryShortcut{}, err
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if err := writeJSONAtomic(p, "shortcut-*.tmp", item); err != nil {
		return queryShortcut{}, err
	}
	return item, nil
}

func (ss *shortcutStore) update(sc shortcutScope, id, name, jql string) (queryShortcut, error) {
	p, err := ss.filePath(sc, id)
	if err != nil {
		return queryShortcut{}, err
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	item, err := readShortcutLocked(p)
	if err != nil {
		return queryShortcut{}, err
	}
	if item.Type == searchModeJQL && jql == "" {
		return queryShortcut{}, errEmptyShortcutJQL
	}
	item.Name = name
	if item.Type == searchModeJQL {
		item.JQL = jql
	}
	if err := writeJSONAtomic(p, "shortcut-*.tmp", item); err != nil {
		return queryShortcut{}, err
	}
	return item, nil
}
