package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/kkevarms/fleet-manager/internal/fsperm"
	"github.com/kkevarms/fleet-manager/internal/proto"
)

// What the hub keeps on disk (hub.json, mode 0600). Telemetry and the command
// queue stay in memory: they are cheap to rebuild, and the queue can hold a
// pool access token that has no business being written down.
type enrollment struct {
	ID        string    `json:"id"`
	TokenHash string    `json:"token_hash"`
	Expires   time.Time `json:"expires"`
	UsesLeft  int       `json:"uses_left"`
	Created   time.Time `json:"created"`
}

type planSummary struct {
	Miner         string    `json:"miner"`
	Algo          string    `json:"algo"`
	PoolURL       string    `json:"pool_url"`
	Worker        string    `json:"worker"`
	WalletPrimary string    `json:"wallet_primary"`
	At            time.Time `json:"at"`
}

type rigRecord struct {
	ID      string       `json:"id"`
	Name    string       `json:"name"`
	KeyHash string       `json:"key_hash"`
	State   string       `json:"state"` // proto.StatePending | proto.StateAccepted
	Joined  time.Time    `json:"joined"`
	Host    proto.Host   `json:"host"`
	Remote  string       `json:"remote"`
	Plan    *planSummary `json:"plan,omitempty"`
}

type state struct {
	Version     int           `json:"version"`
	Admin       *adminCred    `json:"admin,omitempty"`
	SetupCode   *adminCred    `json:"setup_code,omitempty"`
	Rigs        []*rigRecord  `json:"rigs"`
	Enrollments []*enrollment `json:"enrollments"`
}

const stateVersion = 1

func (s *state) rig(id string) *rigRecord {
	for _, r := range s.Rigs {
		if r.ID == id {
			return r
		}
	}
	return nil
}

func (s *state) clone() *state {
	b, _ := json.Marshal(s)
	var c state
	json.Unmarshal(b, &c)
	return &c
}

// store is a small JSON file with atomic saves. At this scale (a home farm of
// up to a few dozen rigs) that is simpler and safer than a database, and it
// keeps the hub a single dependency-free binary.
type store struct {
	mu     sync.Mutex
	path   string
	st     *state
	seen   os.FileInfo // the file as we last wrote or read it
	warned time.Time   // when a failed reload was last logged
}

func openStore(path string) (*store, error) {
	s := &store{path: path}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *store) load() error {
	if err := fsperm.CheckSecretFile(s.path, "run: chmod 600 "+s.path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			s.st = &state{Version: stateVersion}
			s.seen = nil
			return nil
		}
		return err
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		return err
	}
	var st state
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&st); err != nil {
		return fmt.Errorf("reading %s: %w", s.path, err)
	}
	if st.Version != stateVersion {
		return fmt.Errorf("%s is version %d; this hub understands version %d", s.path, st.Version, stateVersion)
	}
	s.st = &st
	s.seen, _ = os.Stat(s.path)
	return nil
}

// refresh reloads the file if something else (the fleet-hub command line)
// changed it since we last looked, so a CLI edit is not overwritten by the
// running hub's next save.
func (s *store) refreshLocked() {
	info, err := os.Stat(s.path)
	switch {
	case err != nil:
		return
	case s.seen == nil, !os.SameFile(s.seen, info), !s.seen.ModTime().Equal(info.ModTime()), s.seen.Size() != info.Size():
		if err := s.load(); err != nil {
			// keep serving the last good state; the next save replaces the file
			if time.Since(s.warned) > time.Minute {
				s.warned = time.Now()
				log.Printf("hub: %s changed but cannot be read (still using what was loaded before): %v", s.path, err)
			}
			return
		}
	}
}

func (s *store) saveLocked(st *state) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".hub.json.*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, s.path); err != nil {
		os.Remove(name)
		return err
	}
	s.seen, _ = os.Stat(s.path)
	return nil
}

// update runs fn on a copy of the state and saves the copy if fn succeeds, so
// a failed change leaves neither memory nor disk half-modified.
func (s *store) update(fn func(*state) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refreshLocked()
	work := s.st.clone()
	if err := fn(work); err != nil {
		return err
	}
	if err := s.saveLocked(work); err != nil {
		return err
	}
	s.st = work
	return nil
}

// view runs fn on the current state. fn must not keep or modify it.
func (s *store) view(fn func(*state)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refreshLocked()
	fn(s.st)
}
