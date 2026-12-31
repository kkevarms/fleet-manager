package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/kkevarms/fleet-manager/internal/fsperm"
)

// The agent writes down what it was told to mine, so a restart (a reboot, a
// power cut, an update of the agent) does not leave the rig idle until someone
// notices. The file holds the same request that started the miner, never
// anything the request could not have said: when it is used, it goes through
// the same checks as a request from the dashboard or the hub.
//
// It lives in the agent's private data folder (<data>/plan.json, mode 0600)
// and can hold a wallet address and a pool access token, so it is treated like
// the access token itself: owned by the agent's user, unreadable to others.
// Stopping a miner from the dashboard or the hub takes it out of the file;
// deleting the file does the same.

const (
	planVersion = 1
	// More than the number of miner profiles the agent knows; stops a runaway
	// or tampered file from being read in full.
	maxPlanned  = 32
	maxPlanSize = 256 << 10
)

// plannedMiner is one miner the rig should be running.
type plannedMiner struct {
	Request FlightSheetRequest `json:"request"`
	Saved   time.Time          `json:"saved"`
}

type planFile struct {
	V      int                     `json:"v"`
	Miners map[string]plannedMiner `json:"miners"`
}

// planStore reads and writes plan.json. Every call loads the file afresh, so
// deleting it (or editing it with the agent stopped) is respected by the next
// call, and nothing in memory can bring back what was removed.
type planStore struct {
	path string
	mu   sync.Mutex
}

func newPlanStore(path string) *planStore { return &planStore{path: path} }

// read returns the saved plan; a missing file is an empty plan.
func (p *planStore) read() (planFile, error) {
	empty := planFile{V: planVersion, Miners: map[string]plannedMiner{}}
	info, err := os.Lstat(p.path)
	if errors.Is(err, os.ErrNotExist) {
		return empty, nil
	}
	if err != nil {
		return empty, err
	}
	if !info.Mode().IsRegular() {
		return empty, fmt.Errorf("%s is not a regular file", p.path)
	}
	if info.Size() > maxPlanSize {
		return empty, fmt.Errorf("%s is too large to be a plan (%d bytes)", p.path, info.Size())
	}
	if err := fsperm.CheckSecretFile(p.path, "run: chmod 600 "+p.path); err != nil {
		return empty, err
	}
	data, err := os.ReadFile(p.path)
	if err != nil {
		return empty, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var f planFile
	if err := dec.Decode(&f); err != nil {
		return empty, fmt.Errorf("reading %s: %w", p.path, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return empty, fmt.Errorf("reading %s: unexpected text after the plan", p.path)
	}
	if f.V != planVersion {
		return empty, fmt.Errorf("%s has version %d; this agent reads version %d", p.path, f.V, planVersion)
	}
	if len(f.Miners) > maxPlanned {
		return empty, fmt.Errorf("%s lists %d miners; at most %d are allowed", p.path, len(f.Miners), maxPlanned)
	}
	for name, m := range f.Miners {
		if name == "" || name != m.Request.Miner {
			return empty, fmt.Errorf("%s: an entry does not match its miner name", p.path)
		}
	}
	if f.Miners == nil {
		f.Miners = map[string]plannedMiner{}
	}
	return f, nil
}

// readForUpdate is read for a caller about to change the file. A file that
// cannot be read is set aside (so nothing is lost) and replaced, rather than
// blocking every plan from then on.
func (p *planStore) readForUpdate() (planFile, error) {
	f, err := p.read()
	if err == nil {
		return f, nil
	}
	aside := p.path + ".unreadable"
	if rerr := os.Rename(p.path, aside); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		return f, fmt.Errorf("%v (and it could not be set aside: %v)", err, rerr)
	}
	return planFile{V: planVersion, Miners: map[string]plannedMiner{}}, nil
}

// write replaces the file in one step, so a power cut leaves the old plan or
// the new one, never half of one. An empty plan removes the file.
func (p *planStore) write(f planFile) error {
	if len(f.Miners) == 0 {
		if err := os.Remove(p.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	f.V = planVersion
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p.path), ".plan.json.*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	fail := func(err error) error {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, p.path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

// Remember records that this miner should be running with this request.
func (p *planStore) Remember(req FlightSheetRequest) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	f, err := p.readForUpdate()
	if err != nil {
		return err
	}
	f.Miners[req.Miner] = plannedMiner{Request: req, Saved: time.Now().UTC().Truncate(time.Second)}
	return p.write(f)
}

// Forget takes one miner out of the plan.
func (p *planStore) Forget(miner string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	f, err := p.readForUpdate()
	if err != nil {
		return err
	}
	if _, ok := f.Miners[miner]; !ok {
		return nil
	}
	delete(f.Miners, miner)
	return p.write(f)
}

// ForgetAll empties the plan.
func (p *planStore) ForgetAll() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, err := p.read(); err == nil {
		return p.write(planFile{})
	}
	// An unreadable file is set aside, which also empties the plan.
	_, err := p.readForUpdate()
	return err
}

// Get returns what the plan says about one miner.
func (p *planStore) Get(miner string) (FlightSheetRequest, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f, err := p.read()
	if err != nil {
		return FlightSheetRequest{}, false, err
	}
	m, ok := f.Miners[miner]
	return m.Request, ok, nil
}

// Planned lists the miners in the plan, sorted by name.
func (p *planStore) Planned() ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f, err := p.read()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(f.Miners))
	for n := range f.Miners {
		names = append(names, n)
	}
	sort.Strings(names)
	return names, nil
}
