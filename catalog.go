package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const catalogURL = "https://raw.githubusercontent.com/fcensor-data/FkCensorData/refs/heads/main/list_v2.json"

var numericID = regexp.MustCompile(`^[0-9]{1,16}$`)
var publicTrackURL = regexp.MustCompile(`^https://raw\.githubusercontent\.com/fcensor-data/FkCensorData_[0-9]+/(refs/heads/main|main)/tracks/[0-9]+(\?v=[0-9]+)?$`)

func catalogID(raw json.RawMessage) string {
	s := string(raw)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	if !numericID.MatchString(s) {
		return ""
	}
	return s
}

type recording struct {
	url        string
	durationMS int64
}
type trackIndex map[string]recording
type indexStore struct {
	current atomic.Pointer[trackIndex]
	mu      sync.Mutex
	etag    string
}
type fileEntry struct {
	ID       json.RawMessage `json:"id"`
	URL      json.RawMessage `json:"url"`
	Version  json.RawMessage `json:"v"`
	Duration int64           `json:"durationMs"`
}
type storage struct {
	Template string                     `json:"urlTemplate"`
	IDs      []json.RawMessage          `json:"trackIds"`
	Tracks   map[string]json.RawMessage `json:"tracks"`
}

// list_v2 uses both bare IDs and objects, and explicit track mappings take
// precedence over template entries. Only the project's public audio stores
// are allowed, never arbitrary URLs or redirects supplied by an index.
func (s storage) insert(index trackIndex, id string, raw json.RawMessage, explicit bool) {
	var e fileEntry
	if len(raw) > 0 && raw[0] == '{' {
		if json.Unmarshal(raw, &e) != nil {
			return
		}
	} else if explicit {
		e.URL = raw
	} else {
		e.ID = raw
	}
	if !explicit {
		id = catalogID(e.ID)
	}
	if !numericID.MatchString(id) {
		return
	}
	if _, exists := index[id]; exists {
		return
	}
	address := strings.ReplaceAll(s.Template, "%%", id)
	if explicit {
		if key := catalogID(e.URL); key != "" {
			address = strings.ReplaceAll(s.Template, "%%", key)
		} else if json.Unmarshal(e.URL, &address) != nil {
			return
		}
	}
	if !strings.Contains(address, "://") {
		address = "https://" + address
	}
	if v := catalogID(e.Version); v != "" && !strings.Contains(address, "?") {
		address += "?v=" + v
	}
	if publicTrackURL.MatchString(address) {
		index[id] = recording{address, e.Duration}
	}
}
func parseIndex(b []byte) (trackIndex, error) {
	var doc struct {
		Sources []struct {
			Versions json.RawMessage `json:"supportedVersions"`
			Stores   []storage       `json:"tracksStorages"`
		} `json:"sources"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	index := trackIndex{}
	for i := len(doc.Sources) - 1; i >= 0; i-- {
		s := doc.Sources[i]
		if len(s.Versions) > 0 && string(s.Versions) != "null" && string(s.Versions) != "[]" {
			continue
		}
		for _, store := range s.Stores {
			for id, v := range store.Tracks {
				store.insert(index, id, v, true)
			}
			for _, v := range store.IDs {
				store.insert(index, "", v, false)
			}
		}
	}
	if len(index) == 0 {
		return nil, fmt.Errorf("no supported recordings in index")
	}
	return index, nil
}
func publicGet(ctx context.Context, client *http.Client, address string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	r, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if r.StatusCode != http.StatusOK {
		r.Body.Close()
		return nil, fmt.Errorf("HTTP %d", r.StatusCode)
	}
	return r, nil
}

// Revalidate on a match as well as periodically. A failed request invalidates
// the previous index: lights and the original player keep running offline.
func (s *indexStore) update(ctx context.Context, c *http.Client) (index *trackIndex, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() {
		if err != nil {
			s.current.Store(nil)
			s.etag = ""
		}
	}()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, catalogURL, nil)
	if err != nil {
		return nil, err
	}
	if s.etag != "" {
		req.Header.Set("If-None-Match", s.etag)
	}
	r, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	if old := s.current.Load(); r.StatusCode == http.StatusNotModified && old != nil {
		return old, nil
	}
	if r.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("index HTTP %d", r.StatusCode)
	}
	b, err := readAllLimited(r.Body, 4<<20)
	if err != nil {
		return nil, err
	}
	parsed, err := parseIndex(b)
	if err != nil {
		return nil, err
	}
	s.etag = r.Header.Get("ETag")
	s.current.Store(&parsed)
	return &parsed, nil
}
func (s *indexStore) refresh(ctx context.Context, c *http.Client) {
	var next time.Time
	for ctx.Err() == nil {
		if s.current.Load() == nil || time.Now().After(next) {
			if _, err := s.update(ctx, c); err == nil {
				next = time.Now().Add(10 * time.Minute)
			}
		}
		if !waitFor(ctx, time.Minute) {
			return
		}
	}
}
