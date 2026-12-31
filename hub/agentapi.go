package main

import (
	"crypto/subtle"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kkevarms/fleet-manager/internal/httpx"
	"github.com/kkevarms/fleet-manager/internal/proto"
)

// maxAgentBody caps what a rig may send in one call.
const maxAgentBody = 256 << 10

// cleanText makes a rig-supplied string safe to store and show: valid UTF-8,
// no control characters, bounded length.
func cleanText(s string, max int) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "?")
	}
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if len(s) > max {
		s = s[:max]
		for !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return s
}

func cleanHost(h proto.Host) proto.Host {
	return proto.Host{
		Hostname:     cleanText(h.Hostname, 64),
		OS:           cleanText(h.OS, 32),
		Arch:         cleanText(h.Arch, 32),
		AgentVersion: cleanText(h.AgentVersion, 32),
	}
}

func cleanStatus(s proto.Status) proto.Status {
	out := proto.Status{Hostname: cleanText(s.Hostname, 64), GPUError: cleanText(s.GPUError, 300)}
	for i, g := range s.GPUs {
		if i >= 64 {
			break
		}
		g.Name = cleanText(g.Name, 100)
		out.GPUs = append(out.GPUs, g)
	}
	for i, m := range s.Miners {
		if i >= 16 {
			break
		}
		m.Miner = cleanText(m.Miner, 48)
		out.Miners = append(out.Miners, m)
	}
	return out
}

// handleEnroll lets a rig that holds a valid join token ask to join. The rig
// is created waiting for the owner's acceptance and gets its own key, which is
// shown to it once and stored only as a hash.
func (h *hub) handleEnroll(w http.ResponseWriter, r *http.Request) {
	var req proto.EnrollRequest
	if !httpx.DecodeJSONLimit(w, r, &req, 16<<10) {
		return
	}
	key := clientKey(r)
	if ok, wait := h.guard.allow(key); !ok {
		tooMany(w, wait)
		return
	}
	host := cleanHost(req.Host)
	tokenHash := hashHex(req.Token)
	now := h.now()
	var resp proto.EnrollResponse
	err := h.st.update(func(s *state) error {
		// forget used-up and expired codes
		live := s.Enrollments[:0]
		for _, e := range s.Enrollments {
			if e.UsesLeft > 0 && now.Before(e.Expires) {
				live = append(live, e)
			}
		}
		s.Enrollments = live

		var match *enrollment
		for _, e := range s.Enrollments { // constant-time over every code, no early exit
			if subtle.ConstantTimeCompare([]byte(e.TokenHash), []byte(tokenHash)) == 1 {
				match = e
			}
		}
		if match == nil {
			return httpx.New(http.StatusForbidden, "that join code is not valid, has expired, or has been used up; make a new one in the dashboard")
		}
		pending := 0
		for _, rg := range s.Rigs {
			if rg.State == proto.StatePending {
				pending++
			}
		}
		if pending >= maxPendingRigs || len(s.Rigs) >= maxRigs {
			return httpx.New(http.StatusTooManyRequests, "too many rigs are waiting or paired; accept or remove some in the dashboard")
		}
		match.UsesLeft--

		rigKey := randomToken(32)
		name := host.Hostname
		if name == "" {
			name = "rig"
		}
		rig := &rigRecord{
			ID:      "r_" + randomToken(8),
			Name:    name,
			KeyHash: hashHex(rigKey),
			State:   proto.StatePending,
			Joined:  now,
			Host:    host,
			Remote:  clientKey(r),
		}
		s.Rigs = append(s.Rigs, rig)
		resp = proto.EnrollResponse{RigID: rig.ID, RigKey: rigKey, PollSeconds: pollSeconds}
		return nil
	})
	if err != nil {
		if e, ok := err.(*httpx.Error); ok && e.Status == http.StatusForbidden {
			h.guard.failed(key)
			h.authLog.printf("auth: bad join code from %s", key)
		}
		httpx.WriteError(w, err)
		return
	}
	h.guard.succeeded(key)
	log := logSafe(host.Hostname)
	h.audit(r, "rig %s (%s) asked to join as %s", resp.RigID, log, proto.StatePending)
	httpx.WriteJSON(w, http.StatusOK, resp)
}

// authRig finds the rig a sync call belongs to, or answers 401. An unknown id
// and a wrong key look the same.
func (h *hub) authRig(w http.ResponseWriter, r *http.Request) (rig rigRecord, ok bool) {
	id := r.Header.Get(proto.RigIDHeader)
	auth := r.Header.Get("Authorization")
	const prefix = "bearer "
	var presented string
	if len(auth) > len(prefix) && strings.EqualFold(auth[:len(prefix)], prefix) {
		presented = strings.TrimSpace(auth[len(prefix):])
	}
	presentedHash := hashHex(presented)
	found := false
	h.st.view(func(s *state) {
		if rg := s.rig(id); rg != nil && hashEqual(rg.KeyHash, presentedHash) && presented != "" {
			rig, found = *rg, true
		}
	})
	if !found {
		h.authLog.printf("auth: rejected rig call from %s for rig %s", clientKey(r), quote(id))
		httpx.WriteErr(w, http.StatusUnauthorized, "this rig is not known to the hub (it may have been removed); run `fleet-agent join` again")
		return rigRecord{}, false
	}
	return rig, true
}

// handleSync is the rig's check-in: it reports status and command results, and
// receives the commands queued for it.
func (h *hub) handleSync(w http.ResponseWriter, r *http.Request) {
	rig, ok := h.authRig(w, r)
	if !ok {
		return
	}
	var req proto.SyncRequest
	if !httpx.DecodeJSONLimit(w, r, &req, maxAgentBody) {
		return
	}
	now := h.now()
	status := cleanStatus(req.Status)
	host := cleanHost(req.Host)

	h.mu.Lock()
	rt := h.runtimeFor(rig.ID)
	rt.lastSeen = now
	rt.status = status
	var applied []*cmdRecord
	for i, res := range req.Results {
		if i >= maxCommands {
			break
		}
		for _, c := range rt.cmds {
			if c.Cmd.ID == res.ID && (c.State == "sent" || c.State == "queued") {
				c.Done = now
				c.Detail = cleanText(res.Detail, 300)
				if res.OK {
					c.State = "ok"
					applied = append(applied, c)
				} else {
					c.State = "failed"
				}
			}
		}
	}
	var out []proto.Command
	if rig.State == proto.StateAccepted {
		for _, c := range rt.cmds {
			if len(out) >= 5 {
				break
			}
			stale := c.State == "sent" && now.Sub(c.Sent) > 90*time.Second // the rig never answered
			if c.State == "queued" || stale {
				c.State, c.Sent = "sent", now
				out = append(out, c.Cmd)
			}
		}
	}
	h.mu.Unlock()

	// remember what is now running on the rig, and keep its host details fresh
	if len(applied) > 0 || host != rig.Host {
		h.st.update(func(s *state) error {
			rg := s.rig(rig.ID)
			if rg == nil {
				return nil
			}
			if host.Hostname != "" {
				rg.Host = host
			}
			for _, c := range applied {
				if c.plan != nil {
					p := *c.plan
					rg.Plan = &p
				}
				if c.Cmd.Type == proto.CmdStopMiners {
					rg.Plan = nil
				}
			}
			return nil
		})
	}
	httpx.WriteJSON(w, http.StatusOK, proto.SyncResponse{State: rig.State, Commands: out, PollSeconds: pollSeconds})
}
