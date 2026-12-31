package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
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

// planIOError is a failure to reach the file (as opposed to a file that is
// there but cannot be trusted). A caller that is about to change the plan must
// not replace a file it merely failed to read.
type planIOError struct{ err error }

func (e *planIOError) Error() string { return e.err.Error() }
func (e *planIOError) Unwrap() error { return e.err }

func emptyPlan() planFile { return planFile{V: planVersion, Miners: map[string]plannedMiner{}} }

// read returns the saved plan; a missing file is an empty plan.
func (p *planStore) read() (planFile, error) {
	empty := emptyPlan()
	info, err := os.Lstat(p.path)
	if errors.Is(err, os.ErrNotExist) {
		return empty, nil
	}
	if err != nil {
		return empty, &planIOError{err}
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
		return empty, &planIOError{err}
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

// readForUpdate is read for a caller about to change the file. A file that is
// there but cannot be trusted (it is damaged, written by a newer agent, or
// readable by others) is set aside, mode 0600 and logged, and replaced, rather
// than blocking every plan from then on. A file that could not be reached at
// all is left alone and the error is returned.
func (p *planStore) readForUpdate() (planFile, error) {
	f, err := p.read()
	if err == nil {
		return f, nil
	}
	var ioe *planIOError
	if errors.As(err, &ioe) {
		return f, err
	}
	aside := p.path + ".unreadable"
	if _, serr := os.Lstat(aside); serr == nil {
		aside += "-" + strconv.FormatInt(time.Now().Unix(), 10) // keep an earlier one
	}
	if rerr := os.Rename(p.path, aside); rerr != nil {
		return f, fmt.Errorf("%v (and it could not be set aside: %v)", err, rerr)
	}
	os.Chmod(aside, 0o600) // it holds the same secrets as the plan did
	log.Printf("WARNING: the saved plan could not be used (%v). It was moved to %s, with the pool token it may hold; delete that file when you no longer need it. Miners that were only in it will not start again after a restart.", err, aside)
	return emptyPlan(), nil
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

// RememberKeeping records that this miner should be running with this request.
// Of the other miners in the plan, only those in keep stay: the ones running
// right now. A miner that was planned but is not running (it crashed, or its
// resume has not happened yet) is replaced by the miner started now, so a
// rig switched from one miner to another does not bring the old one back after
// the next restart.
func (p *planStore) RememberKeeping(req FlightSheetRequest, keep map[string]bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	f, err := p.readForUpdate()
	if err != nil {
		return err
	}
	for name := range f.Miners {
		if name != req.Miner && !keep[name] {
			delete(f.Miners, name)
		}
	}
	f.Miners[req.Miner] = plannedMiner{Request: req, Saved: time.Now().UTC().Truncate(time.Second)}
	return p.write(f)
}

// Remember records that this miner should be running, leaving the rest alone.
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

// Forget takes one miner out of the plan and says whether it was in it.
func (p *planStore) Forget(miner string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f, err := p.readForUpdate()
	if err != nil {
		return false, err
	}
	if _, ok := f.Miners[miner]; !ok {
		return false, nil
	}
	delete(f.Miners, miner)
	return true, p.write(f)
}

// ForgetAll empties the plan and says how many miners it held.
func (p *planStore) ForgetAll() (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f, err := p.readForUpdate()
	if err != nil {
		return 0, err
	}
	n := len(f.Miners)
	if n == 0 {
		return 0, nil
	}
	return n, p.write(planFile{})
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

// CleanTemp removes what a write that was cut short (a power cut between
// creating the temporary file and renaming it) left behind. They hold the same
// secrets as the plan. Call it only when no write can be under way, at start.
func (p *planStore) CleanTemp() {
	p.mu.Lock()
	defer p.mu.Unlock()
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(p.path), ".plan.json.*"))
	for _, f := range left {
		if strings.HasPrefix(filepath.Base(f), ".plan.json.") {
			os.Remove(f)
		}
	}
}
