package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/kkevarms/fleet-manager/internal/httpx"
)

// rememberPlan writes down that a miner should be running. A failure does not
// undo the start (the miner is running); it is returned as text for the caller
// to show, because the rig will then not come back by itself after a restart.
func (s *server) rememberPlan(req FlightSheetRequest) string {
	if err := s.plan.Remember(req); err != nil {
		log.Printf("WARNING: could not save the plan for %s, so it will not start again by itself after a restart: %v", req.Miner, err)
		return fmt.Sprintf("could not save the plan (%v), so this miner will not start again by itself after a restart", err)
	}
	return ""
}

// forgetPlan takes a miner out of the plan, so it is not started again.
func (s *server) forgetPlan(miner string) {
	if err := s.plan.Forget(miner); err != nil {
		log.Printf("WARNING: could not update the saved plan for %s, so it may start again after a restart: %v", miner, err)
	}
}

// forgetAllPlans empties the plan, so nothing is started again.
func (s *server) forgetAllPlans() {
	if err := s.plan.ForgetAll(); err != nil {
		log.Printf("WARNING: could not clear the saved plan, so miners may start again after a restart: %v", err)
	}
}

// resumeDelays are the waits before each try to start a saved plan after the
// agent starts. The first gives a rebooted rig a moment to bring up its GPU
// driver (and lets a command from the hub arrive first); later ones cover a
// driver or a drive that takes longer. After the last, the agent gives up for
// this start; the plan stays saved for the next one.
var resumeDelays = []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 90 * time.Second, 3 * time.Minute}

// resumePlanned starts again the miners the agent was told to run before it
// last stopped. It goes through the same checks as an apply from the dashboard.
func (s *server) resumePlanned(ctx context.Context) {
	names, err := s.plan.Planned()
	if err != nil {
		log.Printf("WARNING: not resuming mining, the saved plan cannot be read: %v", err)
		return
	}
	if len(names) == 0 {
		return
	}
	delays := append([]time.Duration(nil), resumeDelays...)
	log.Printf("resuming %v from the saved plan in %s in %s (to cancel, press Stop on the dashboard, or delete that file)", names, s.layout.PlanFile, delays[0])
	for _, n := range names {
		go s.resumeMiner(ctx, n, delays)
	}
}

func (s *server) resumeMiner(ctx context.Context, name string, delays []time.Duration) {
	for i, wait := range delays {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		done, err := s.resumeOnce(name)
		if done && err == nil {
			return
		}
		switch {
		case done:
			log.Printf("not resuming %s: %v. It stays in %s until you start or stop it from the dashboard.", name, err, s.layout.PlanFile)
			return
		case i == len(delays)-1:
			log.Printf("could not resume %s: %v. Giving up until the agent next starts; start it from the dashboard if you want it now.", name, err)
			return
		default:
			log.Printf("could not resume %s yet: %v. Trying again in %s.", name, err, delays[i+1])
		}
	}
}

// resumeOnce makes one try. done says there is nothing more to try: it worked,
// the plan was cancelled meanwhile, or the plan can never be started as it is.
func (s *server) resumeOnce(name string) (done bool, err error) {
	s.minerMu.Lock()
	defer s.minerMu.Unlock()

	req, ok, err := s.plan.Get(name)
	if err != nil {
		return true, err
	}
	if !ok {
		return true, nil // stopped, or replaced by another plan, while waiting
	}
	if minerAlive(name) {
		return true, nil // already started by hand from the dashboard or by the hub
	}
	ps, err := s.prepareSheet(req)
	if err != nil {
		var he *httpx.Error
		permanent := errors.As(err, &he) && (he.Status == http.StatusBadRequest || he.Status == http.StatusUnprocessableEntity)
		return permanent, err
	}
	if ps.res.Mode != "cli_args" {
		return true, fmt.Errorf("%s is not a miner this agent starts", ps.profile.DisplayName)
	}
	if pid, found := foreignProcess(ps.paths.Binary); found {
		return true, fmt.Errorf("%s is already running (process %d) but not under this agent, so a second copy was not started", ps.profile.DisplayName, pid)
	}
	if _, err := s.runSheet(ps, "resuming after a restart"); err != nil {
		return false, err
	}
	// A miner that dies at once (a driver not ready yet, a bad pool) has not
	// resumed; the next try may find it ready.
	if !stillRunning(name, startCheck) {
		return false, fmt.Errorf("%s started and stopped straight away (see %s)", ps.profile.DisplayName, ps.paths.Log)
	}
	log.Printf("resumed %s", ps.profile.DisplayName)
	return true, nil
}

// minerAlive reports whether the agent has this miner running right now.
func minerAlive(name string) bool {
	for _, m := range listRunningMiners() {
		if m.Miner == name && m.Alive {
			return true
		}
	}
	return false
}
