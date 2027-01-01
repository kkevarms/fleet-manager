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
//
// Only the inputs the miner's profile uses are kept, so a pool token typed
// for another miner is not stored for one that never reads it. Of the other
// miners in the plan, the ones running now stay and the rest are replaced: a
// rig switched from one miner to another must not bring the first back.
func (s *server) rememberPlan(req FlightSheetRequest) string {
	if profile, ok := s.registry.Get(req.Miner); ok {
		used := profile.UsedInputs()
		if !used["wallet.secondary"] {
			req.Wallet.Secondary = ""
		}
		if !used["wallet.access_token"] {
			req.Wallet.AccessToken = ""
		}
	}
	keep := map[string]bool{}
	for _, m := range listRunningMiners() {
		if m.Alive {
			keep[m.Miner] = true
		}
	}
	if err := s.plan.RememberKeeping(req, keep); err != nil {
		log.Printf("WARNING: could not save the plan for %s, so it will not start again by itself after a restart: %v", req.Miner, err)
		return fmt.Sprintf("could not save the plan (%v), so this miner will not start again by itself after a restart", err)
	}
	return ""
}

// forgetPlan takes a miner out of the plan, so it is not started again. It says
// whether the miner was in the plan, and, if the plan could not be changed,
// what to tell the owner.
func (s *server) forgetPlan(miner string) (removed bool, note string) {
	removed, err := s.plan.Forget(miner)
	if err != nil {
		log.Printf("WARNING: could not update the saved plan for %s, so it may start again after a restart: %v", miner, err)
		return false, fmt.Sprintf("could not update the saved plan (%v), so it may start again after a restart", err)
	}
	return removed, ""
}

// forgetAllPlans empties the plan, so nothing is started again.
func (s *server) forgetAllPlans() (removed int, note string) {
	removed, err := s.plan.ForgetAll()
	if err != nil {
		log.Printf("WARNING: could not clear the saved plan, so miners may start again after a restart: %v", err)
		return 0, fmt.Sprintf("could not clear the saved plan (%v), so miners may start again after a restart", err)
	}
	return removed, ""
}

// resumeDelays are the waits before each try to start a saved plan after the
// agent starts. The first gives a rebooted rig a moment to bring up its GPU
// driver (and lets a command from the hub arrive first); later ones cover a
// driver or a drive that takes longer. After the last, the agent gives up for
// this start; the plan stays saved for the next one.
var resumeDelays = defaultResumeDelays()

func defaultResumeDelays() []time.Duration {
	return []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 90 * time.Second, 3 * time.Minute}
}

// resumeWatch is how long a resumed miner must stay up to count as resumed. A
// miner started before its GPU driver or its network is ready often runs for a
// few seconds before it gives up; one that stops inside this time is tried
// again later. Past it, keeping a miner alive is not something the agent does.
var resumeWatch = defaultResumeWatch

const defaultResumeWatch = 30 * time.Second

// resumePlanned starts again the miners the agent was told to run before it
// last stopped. It goes through the same checks as an apply from the dashboard.
func (s *server) resumePlanned(ctx context.Context) {
	s.plan.CleanTemp()
	names, err := s.plan.Planned()
	if err != nil {
		log.Printf("WARNING: not resuming mining, the saved plan cannot be read: %v", err)
		return
	}
	if len(names) == 0 {
		return
	}
	delays := append([]time.Duration(nil), resumeDelays...)
	log.Printf("resuming %v from the saved plan in %s in %s (to cancel, press Stop on the dashboard or the hub, or delete that file)", names, s.layout.PlanFile, delays[0])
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
		out, err := s.resumeOnce(name)
		if out == resumeStarted {
			if stayed, werr := s.watchResumed(ctx, name); stayed {
				if ctx.Err() == nil {
					log.Printf("resumed %s (it has stayed up for %s)", name, resumeWatch)
				}
				return
			} else {
				out, err = resumeLater, werr
			}
		}
		switch {
		case out == resumeFinished:
			return
		case out == resumeFinal:
			log.Printf("not resuming %s: %v. It stays in %s until you start or stop it.", name, err, s.layout.PlanFile)
			return
		case i == len(delays)-1:
			log.Printf("could not resume %s: %v. Giving up until the agent next starts; start it from the dashboard if you want it now.", name, err)
			return
		default:
			log.Printf("could not resume %s yet: %v. Trying again in %s.", name, err, delays[i+1])
		}
	}
}

type resumeOutcome int

const (
	resumeFinished resumeOutcome = iota // nothing more to do: it is running, or the plan was cancelled
	resumeStarted                       // started now; the caller watches it
	resumeLater                         // cannot be started now; try again
	resumeFinal                         // can never work as the plan stands
)

// resumeOnce makes one try, under the lock the dashboard and the hub take to
// change what runs, so it cannot start a miner that was just stopped or
// replaced.
func (s *server) resumeOnce(name string) (resumeOutcome, error) {
	s.minerMu.Lock()
	defer s.minerMu.Unlock()

	req, ok, err := s.plan.Get(name)
	if err != nil {
		return resumeFinal, err
	}
	if !ok {
		return resumeFinished, nil // stopped, or replaced by another plan, while waiting
	}
	if minerAlive(name) {
		return resumeFinished, nil // already started from the dashboard or by the hub
	}
	ps, err := s.prepareSheet(req)
	if err != nil {
		var he *httpx.Error
		if errors.As(err, &he) && (he.Status == http.StatusBadRequest || he.Status == http.StatusUnprocessableEntity) {
			return resumeFinal, err // the plan no longer passes the checks (a changed profile, an edited file)
		}
		return resumeLater, err
	}
	if ps.res.Mode != "cli_args" {
		return resumeFinal, fmt.Errorf("%s is not a miner this agent starts", ps.profile.DisplayName)
	}
	if pid, found := foreignProcess(ps.paths.Binary); found {
		return resumeLater, fmt.Errorf("%s is already running (process %d) but not under this agent, so a second copy was not started", ps.profile.DisplayName, pid)
	}
	if _, err := s.runSheet(ps, "resuming after a restart"); err != nil {
		return resumeLater, err
	}
	return resumeStarted, nil
}

// watchResumed waits for resumeWatch and reports whether the miner stayed up
// the whole time. A miner that stops because the owner stopped it (it is no
// longer in the plan) counts as staying up: there is nothing to try again.
func (s *server) watchResumed(ctx context.Context, name string) (stayed bool, err error) {
	start := time.Now()
	deadline := start.Add(resumeWatch)
	for time.Now().Before(deadline) {
		if !minerAlive(name) {
			if _, planned, perr := s.plan.Get(name); perr == nil && !planned {
				return true, nil
			}
			return false, fmt.Errorf("%s stopped %s after it started (see its log in %s)", name, time.Since(start).Round(time.Second), s.layout.LogsDir)
		}
		select {
		case <-ctx.Done():
			return true, nil
		case <-time.After(50 * time.Millisecond):
		}
	}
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
