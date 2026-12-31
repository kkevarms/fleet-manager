package main

import (
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/kkevarms/fleet-manager/agent/minerconfig"
	"github.com/kkevarms/fleet-manager/internal/httpx"
	"github.com/kkevarms/fleet-manager/internal/proto"
)

const hotTempC = 85

type cmdView struct {
	ID     string    `json:"id"`
	Title  string    `json:"title"`
	State  string    `json:"state"` // queued | sent | ok | failed
	Detail string    `json:"detail,omitempty"`
	At     time.Time `json:"at"`
}

type rigView struct {
	ID       string        `json:"id"`
	Name     string        `json:"name"`
	State    string        `json:"state"`  // pending | accepted
	Health   string        `json:"health"` // new | offline | mining | idle | hot
	Online   bool          `json:"online"`
	LastSeen *time.Time    `json:"last_seen,omitempty"`
	Host     proto.Host    `json:"host"`
	Remote   string        `json:"remote"`
	GPUs     []proto.GPU   `json:"gpus"`
	Miners   []proto.Miner `json:"miners"`
	GPUError string        `json:"gpu_error,omitempty"`
	PowerW   float64       `json:"power_w"`
	MaxTempC float64       `json:"max_temp_c"`
	Plan     *planSummary  `json:"plan,omitempty"`
	// PlanManaged is set when the plan's miner is one the agent only
	// configures (it does not start or watch it), so "no miner running" is
	// expected rather than a problem.
	PlanManaged bool      `json:"plan_managed,omitempty"`
	Joined      time.Time `json:"joined"`
	PairingCode string    `json:"pairing_code"`
	Commands    []cmdView `json:"commands"`
}

type enrollView struct {
	ID       string    `json:"id"`
	Expires  time.Time `json:"expires"`
	UsesLeft int       `json:"uses_left"`
}

type stateView struct {
	Hub struct {
		URL         string `json:"url"`
		Fingerprint string `json:"fingerprint"`
	} `json:"hub"`
	Headline    string       `json:"headline"`
	Attention   int          `json:"attention"`
	Rigs        []rigView    `json:"rigs"`
	Enrollments []enrollView `json:"enrollments"`
}

func (h *hub) online(rt *rigRuntime, now time.Time) bool {
	return rt != nil && !rt.lastSeen.IsZero() && now.Sub(rt.lastSeen) < 3*pollSeconds*time.Second
}

// buildState is everything the dashboard shows, in one call.
func (h *hub) buildState() stateView {
	var v stateView
	v.Hub.URL, v.Hub.Fingerprint = h.advertise, h.fingerprint
	now := h.now()
	var rigs []*rigRecord
	var enrolls []*enrollment
	h.st.view(func(s *state) {
		for _, r := range s.Rigs {
			c := *r
			rigs = append(rigs, &c)
		}
		for _, e := range s.Enrollments {
			c := *e
			enrolls = append(enrolls, &c)
		}
	})

	var accepted, mining, attention, pending, selfRun int
	h.mu.Lock()
	for _, r := range rigs {
		rt := h.rt[r.ID]
		rv := rigView{ID: r.ID, Name: r.Name, State: r.State, Host: r.Host, Remote: r.Remote, Plan: r.Plan, Joined: r.Joined,
			PairingCode: proto.PairingCodeFromDigest(r.KeyHash), GPUs: []proto.GPU{}, Miners: []proto.Miner{}, Commands: []cmdView{}}
		if r.Plan != nil {
			if prof, ok := h.registry.Get(r.Plan.Miner); ok && prof.Invocation == "config_file" {
				rv.PlanManaged = true
			}
		}
		if rt != nil {
			rv.Online = h.online(rt, now)
			if !rt.lastSeen.IsZero() {
				t := rt.lastSeen
				rv.LastSeen = &t
			}
			if rt.status.GPUs != nil {
				rv.GPUs = rt.status.GPUs
			}
			if rt.status.Miners != nil {
				rv.Miners = rt.status.Miners
			}
			rv.GPUError = rt.status.GPUError
			for _, g := range rt.status.GPUs {
				rv.PowerW += g.PowerW
				if g.TempC > rv.MaxTempC {
					rv.MaxTempC = g.TempC
				}
			}
			for i := len(rt.cmds) - 1; i >= 0 && len(rv.Commands) < 5; i-- {
				c := rt.cmds[i]
				at := c.Created
				if !c.Done.IsZero() {
					at = c.Done
				}
				rv.Commands = append(rv.Commands, cmdView{ID: c.Cmd.ID, Title: c.Title, State: c.State, Detail: c.Detail, At: at})
			}
		}
		alive := false
		for _, m := range rv.Miners {
			alive = alive || m.Alive
		}
		switch {
		case r.State == proto.StatePending:
			rv.Health = "new"
			pending++
		case !rv.Online:
			rv.Health = "offline"
			accepted++
			attention++
		case rv.MaxTempC >= hotTempC:
			rv.Health = "hot"
			accepted++
			attention++
		case alive:
			rv.Health = "mining"
			accepted++
			mining++
		default:
			rv.Health = "idle"
			accepted++
			if r.Plan != nil && !rv.PlanManaged { // it should be mining and is not
				attention++
			}
			if rv.PlanManaged {
				selfRun++
			}
		}
		v.Rigs = append(v.Rigs, rv)
	}
	h.mu.Unlock()
	if v.Rigs == nil {
		v.Rigs = []rigView{}
	}
	sort.SliceStable(v.Rigs, func(i, j int) bool {
		a, b := v.Rigs[i], v.Rigs[j]
		if a.State != b.State { // waiting rigs first, in the order they arrived, so a new one never shifts the buttons under the pointer
			return a.State == proto.StatePending
		}
		if a.State == proto.StatePending {
			return a.Joined.Before(b.Joined)
		}
		return a.Name < b.Name
	})
	for _, e := range enrolls {
		if e.UsesLeft > 0 && now.Before(e.Expires) {
			v.Enrollments = append(v.Enrollments, enrollView{ID: e.ID, Expires: e.Expires, UsesLeft: e.UsesLeft})
		}
	}
	if v.Enrollments == nil {
		v.Enrollments = []enrollView{}
	}
	v.Attention = attention

	switch {
	case accepted == 0 && pending == 0:
		v.Headline = "No rigs yet. Add your first rig to get started."
	case accepted == 0:
		v.Headline = fmt.Sprintf("%d new %s waiting for you to accept.", pending, plural(pending, "rig", "rigs"))
	case attention > 0:
		v.Headline = fmt.Sprintf("%d of %d %s need attention.", attention, accepted, plural(accepted, "rig", "rigs"))
	case mining == accepted:
		v.Headline = fmt.Sprintf("All %d %s %s mining.", accepted, plural(accepted, "rig", "rigs"), plural(accepted, "is", "are"))
	case selfRun > 0:
		v.Headline = fmt.Sprintf("%d of %d %s mining. The others have no plan yet, or use a miner you start yourself.", mining, accepted, plural(accepted, "rig", "rigs"))
	default:
		v.Headline = fmt.Sprintf("%d of %d %s mining. The others have no mining plan yet.", mining, accepted, plural(accepted, "rig", "rigs"))
	}
	return v
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func (h *hub) handleState(w http.ResponseWriter, r *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, h.buildState())
}

type profileView struct {
	ID          string   `json:"id"`
	DisplayName string   `json:"display_name"`
	Invocation  string   `json:"invocation"`
	Required    []string `json:"required"`
	NeedsToken  bool     `json:"needs_token"`
}

func (h *hub) handleProfiles(w http.ResponseWriter, r *http.Request) {
	out := []profileView{}
	for _, p := range h.registry.All() {
		req := p.RequiredInputs()
		if req == nil {
			req = []string{}
		}
		out = append(out, profileView{ID: p.ID, DisplayName: p.DisplayName, Invocation: p.Invocation, Required: req, NeedsToken: p.RequiresAccessToken})
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

// ---- join codes --------------------------------------------------------------

func (h *hub) handleNewEnrollment(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Uses    int `json:"uses"`
		Minutes int `json:"minutes"`
	}
	if !httpx.DecodeJSON(w, r, &req) {
		return
	}
	if req.Uses == 0 {
		req.Uses = 1
	}
	if req.Minutes == 0 {
		req.Minutes = 60
	}
	if req.Uses < 1 || req.Uses > 20 {
		httpx.WriteErr(w, http.StatusBadRequest, "a join code can add 1 to 20 rigs")
		return
	}
	if req.Minutes < 5 || req.Minutes > 120 {
		httpx.WriteErr(w, http.StatusBadRequest, "a join code can last from 5 minutes to 2 hours")
		return
	}
	token := randomToken(16)
	now := h.now()
	exp := now.Add(time.Duration(req.Minutes) * time.Minute)
	err := h.st.update(func(s *state) error {
		live := s.Enrollments[:0]
		for _, e := range s.Enrollments {
			if e.UsesLeft > 0 && now.Before(e.Expires) {
				live = append(live, e)
			}
		}
		s.Enrollments = live
		if len(s.Enrollments) >= 20 {
			return httpx.Conflict("there are already 20 join codes open; wait for some to expire")
		}
		s.Enrollments = append(s.Enrollments, &enrollment{
			ID: "e_" + randomToken(6), TokenHash: hashHex(token), Expires: exp, UsesLeft: req.Uses, Created: now,
		})
		return nil
	})
	if err != nil {
		writeHubError(w, err)
		return
	}
	code := proto.JoinCode{V: 1, Hub: h.advertise, FP: h.fingerprint, Token: token}.Encode()
	h.audit(r, "made a join code for %d rig(s), valid %d minutes", req.Uses, req.Minutes)
	linux, windows, pairLinux, pairWindows := joinCommands(h.installBase, code)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"code":                 code,
		"expires":              exp,
		"uses":                 req.Uses,
		"command":              linux,
		"command_windows":      windows,
		"command_pair":         pairLinux,
		"command_pair_windows": pairWindows,
	})
}

// handleRevokeEnrollment cancels a join code that is still open (it leaked, or
// was made by mistake).
func (h *hub) handleRevokeEnrollment(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := h.st.update(func(s *state) error {
		for i, e := range s.Enrollments {
			if e.ID == id {
				s.Enrollments = append(s.Enrollments[:i], s.Enrollments[i+1:]...)
				return nil
			}
		}
		return httpx.New(http.StatusNotFound, "no such join code (it may already have expired)")
	})
	if err != nil {
		writeHubError(w, err)
		return
	}
	h.audit(r, "revoked join code %s", id)
	httpx.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---- rigs --------------------------------------------------------------------

func (h *hub) rigID(r *http.Request) string { return r.PathValue("id") }

func notFoundRig() error { return httpx.New(http.StatusNotFound, "no such rig") }

func (h *hub) handleAccept(w http.ResponseWriter, r *http.Request) {
	id := h.rigID(r)
	err := h.st.update(func(s *state) error {
		rg := s.rig(id)
		if rg == nil {
			return notFoundRig()
		}
		rg.State = proto.StateAccepted
		return nil
	})
	if err != nil {
		writeHubError(w, err)
		return
	}
	h.audit(r, "accepted rig %s", id)
	httpx.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *hub) handleRename(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	if !httpx.DecodeJSON(w, r, &req) {
		return
	}
	name := cleanText(req.Name, 64)
	if name == "" {
		httpx.WriteErr(w, http.StatusBadRequest, "give the rig a name")
		return
	}
	id := h.rigID(r)
	err := h.st.update(func(s *state) error {
		rg := s.rig(id)
		if rg == nil {
			return notFoundRig()
		}
		rg.Name = name
		return nil
	})
	if err != nil {
		writeHubError(w, err)
		return
	}
	h.audit(r, "renamed rig %s", id)
	httpx.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleRemove forgets a rig. Its key stops working at once, so a rig that was
// removed (or stolen, or sold) can no longer talk to the hub.
func (h *hub) handleRemove(w http.ResponseWriter, r *http.Request) {
	id := h.rigID(r)
	err := h.st.update(func(s *state) error {
		for i, rg := range s.Rigs {
			if rg.ID == id {
				s.Rigs = append(s.Rigs[:i], s.Rigs[i+1:]...)
				return nil
			}
		}
		return notFoundRig()
	})
	if err != nil {
		writeHubError(w, err)
		return
	}
	h.mu.Lock()
	delete(h.rt, id)
	h.mu.Unlock()
	h.audit(r, "removed rig %s", id)
	httpx.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// queue adds a command for an accepted rig.
func (h *hub) queue(id string, cmd proto.Command, title string, plan *planSummary) (string, error) {
	var exists, accepted bool
	h.st.view(func(s *state) {
		if rg := s.rig(id); rg != nil {
			exists, accepted = true, rg.State == proto.StateAccepted
		}
	})
	if !exists {
		return "", notFoundRig()
	}
	if !accepted {
		return "", httpx.Conflict("accept this rig first")
	}
	cmd.ID = "c_" + randomToken(8)
	h.mu.Lock()
	defer h.mu.Unlock()
	rt := h.runtimeFor(id)
	for len(rt.cmds) >= maxCommands { // forget the oldest finished one to make room
		dropped := false
		for i, c := range rt.cmds {
			if c.State == "ok" || c.State == "failed" {
				rt.cmds = append(rt.cmds[:i], rt.cmds[i+1:]...)
				dropped = true
				break
			}
		}
		if !dropped {
			return "", httpx.Conflict("this rig has too many commands waiting; it may be offline")
		}
	}
	rt.cmds = append(rt.cmds, &cmdRecord{Cmd: cmd, Title: title, State: "queued", Created: h.now(), plan: plan})
	return cmd.ID, nil
}

// validatePlan runs the plan through the same checks the agent will apply, so
// the owner hears about a mistake now instead of from the rig a moment later.
func (h *hub) validatePlan(p proto.Plan) (minerconfig.MinerProfile, error) {
	prof, ok := h.registry.Get(p.Miner)
	if !ok {
		return prof, httpx.BadRequest("unknown miner %q", truncate(p.Miner, 48))
	}
	in := minerconfig.RenderInput{
		Algo: p.Algo, PoolURL: p.PoolURL, Worker: p.Worker,
		Wallet: minerconfig.Wallet{Primary: p.Wallet.Primary, Secondary: p.Wallet.Secondary, AccessToken: p.Wallet.AccessToken},
	}
	if err := in.Validate(); err != nil {
		return prof, httpx.BadRequest("%v", err)
	}
	if _, err := prof.Render(in); err != nil {
		return prof, httpx.Unprocessable("%v", err)
	}
	return prof, nil
}

func (h *hub) handlePlan(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Plan proto.Plan `json:"plan"`
	}
	if !httpx.DecodeJSON(w, r, &req) {
		return
	}
	prof, err := h.validatePlan(req.Plan)
	if err != nil {
		writeHubError(w, err)
		return
	}
	id := h.rigID(r)
	plan := req.Plan
	summary := &planSummary{
		Miner: plan.Miner, Algo: plan.Algo, PoolURL: plan.PoolURL, Worker: plan.Worker,
		WalletPrimary: plan.Wallet.Primary, At: h.now(),
	}
	cid, err := h.queue(id, proto.Command{Type: proto.CmdApplyPlan, Plan: &plan}, "Apply plan: "+prof.DisplayName, summary)
	if err != nil {
		writeHubError(w, err)
		return
	}
	h.audit(r, "queued plan %s for rig %s (miner %s)", cid, id, plan.Miner)
	httpx.WriteJSON(w, http.StatusOK, map[string]string{"command_id": cid})
}

func (h *hub) handleStop(w http.ResponseWriter, r *http.Request) {
	id := h.rigID(r)
	cid, err := h.queue(id, proto.Command{Type: proto.CmdStopMiners}, "Stop mining", nil)
	if err != nil {
		writeHubError(w, err)
		return
	}
	h.audit(r, "queued stop %s for rig %s", cid, id)
	httpx.WriteJSON(w, http.StatusOK, map[string]string{"command_id": cid})
}

func (h *hub) handlePower(w http.ResponseWriter, r *http.Request) {
	var req struct {
		GPUIndex int `json:"gpu_index"`
		Watts    int `json:"watts"`
	}
	if !httpx.DecodeJSON(w, r, &req) {
		return
	}
	if req.GPUIndex < 0 || req.GPUIndex > 63 || req.Watts < 50 || req.Watts > 1500 {
		httpx.WriteErr(w, http.StatusBadRequest, "choose a GPU number from 0 to 63 and a power limit from 50 to 1500 W")
		return
	}
	id := h.rigID(r)
	cid, err := h.queue(id, proto.Command{Type: proto.CmdSetPowerLimit, GPUIndex: req.GPUIndex, Watts: req.Watts},
		fmt.Sprintf("Set GPU %d power limit to %d W", req.GPUIndex, req.Watts), nil)
	if err != nil {
		writeHubError(w, err)
		return
	}
	h.audit(r, "queued power limit %s for rig %s", cid, id)
	httpx.WriteJSON(w, http.StatusOK, map[string]string{"command_id": cid})
}
