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
	// Controls and invisible format characters (bidi overrides, zero-width
	// joiners, line separators) go: they let a name reorder or hide the text
	// around it.
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Co, unicode.Cs, unicode.Zl, unicode.Zp) {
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

// clamp keeps a reported number inside what a real card could say, so one rig
// cannot send values (1e308 W) that break the totals on everybody's dashboard.
func clamp(v, lo, hi float64) float64 {
	switch {
	case v != v: // NaN
		return lo
	case v < lo:
		return lo
	case v > hi:
		return hi
	}
	return v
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
		g.Index = int(clamp(float64(g.Index), 0, 63))
		g.TempC = clamp(g.TempC, -50, 200)
		g.PowerW = clamp(g.PowerW, 0, 5000)
		g.PowerLimitW = clamp(g.PowerLimitW, 0, 5000)
		g.ClockMHz = int(clamp(float64(g.ClockMHz), 0, 10000))
		g.MemClockMHz = int(clamp(float64(g.MemClockMHz), 0, 50000))
		g.UtilPct = int(clamp(float64(g.UtilPct), 0, 100))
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
	if ok, wait := h.joinGuard.attempt(key); !ok {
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
			Remote:  peerAddr(r),
		}
		s.Rigs = append(s.Rigs, rig)
		resp = proto.EnrollResponse{RigID: rig.ID, RigKey: rigKey, PollSeconds: pollSeconds}
		return nil
	})
	if err != nil {
		if e, ok := err.(*httpx.Error); ok && e.Status == http.StatusForbidden {
			h.authLog.printf("auth: bad join code from %s", peerAddr(r))
		}
		writeHubError(w, err)
		return
	}
	h.joinGuard.forgive(key)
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
		h.authLog.printf("auth: rejected rig call from %s for rig %s", peerAddr(r), quote(id))
		httpx.WriteErr(w, http.StatusUnauthorized, "this rig is not known to the hub (it may have been removed); run `fleet-agent join` again")
		return rigRecord{}, false
	}
	return rig, true
}

// commandTTL is how long a command may wait for a rig that is not checking in.
// Past that it is dropped (and shown as failed): a rig that comes back days
// later must not suddenly run an old stop or an old plan.
const commandTTL = 30 * time.Minute

// redeliverAfter is how long a command may stay "sent" without an answer before
// the hub offers it again.
const redeliverAfter = 90 * time.Second

// maxPerSync is the most commands handed to a rig in one check-in.
const maxPerSync = 5

// handleSync is the rig's check-in: it reports status and command results, and
// receives the commands queued for it.
func (h *hub) handleSync(w http.ResponseWriter, r *http.Request) {
	rig, ok := h.authRig(w, r)
	if !ok {
		return
	}
	now := h.now()

	// The rate limit comes before the body is read and cleaned: a refused call
	// should cost almost nothing, whatever it sends.
	h.mu.Lock()
	rt := h.runtimeFor(rig.ID)
	// A rig has no reason to call more than a few times a second; a faster one
	// is broken or hostile.
	if h.minSyncGap > 0 && !rt.lastCall.IsZero() && time.Since(rt.lastCall) < h.minSyncGap {
		h.mu.Unlock()
		w.Header().Set("Retry-After", "1")
		httpx.WriteErr(w, http.StatusTooManyRequests, "calling too often; wait a few seconds between check-ins")
		return
	}
	rt.lastCall = time.Now()
	h.mu.Unlock()

	var req proto.SyncRequest
	if !httpx.DecodeJSONLimit(w, r, &req, maxAgentBody) {
		return
	}
	status := cleanStatus(req.Status)
	host := cleanHost(req.Host)

	h.mu.Lock()
	rt = h.runtimeFor(rig.ID)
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
		// Old commands go first, whether the rig never fetched them or fetched
		// them and never answered: a rig that comes back after a long time must
		// not run an old stop or plan (and never ahead of a newer one).
		for _, c := range rt.cmds {
			if (c.State == "queued" || c.State == "sent") && now.Sub(c.Created) > commandTTL {
				c.State, c.Done = "failed", now
				c.Detail = "the rig did not answer within " + commandTTL.String() + ", so this was dropped; send it again"
			}
		}
		for i, c := range rt.cmds {
			switch {
			case c.State == "sent" && now.Sub(c.Sent) > redeliverAfter:
				if finishedAfter(rt.cmds[i+1:]) { // the rig has since done something newer: do not run this over it
					c.State, c.Done = "failed", now
					c.Detail = "no answer from the rig, and a newer command has run since"
				} else if len(out) < maxPerSync {
					c.Sent = now
					out = append(out, c.Cmd)
				}
			case c.State == "queued" && len(out) < maxPerSync:
				c.State, c.Sent = "sent", now
				out = append(out, c.Cmd)
			}
		}
	}
	h.mu.Unlock()

	// Remember what is now running on the rig. Only a rig the owner has
	// accepted may change the details the dashboard shows for it, and the file
	// is written only when something really changed.
	hostChanged := rig.State == proto.StateAccepted && host.Hostname != "" && host != rig.Host
	if len(applied) > 0 || hostChanged {
		err := h.st.update(func(s *state) error {
			rg := s.rig(rig.ID)
			if rg == nil {
				return nil
			}
			if hostChanged {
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
		if err != nil {
			h.authLog.printf("could not save the hub's state after a check-in from rig %s: %v", quote(rig.ID), err)
		}
	}
	httpx.WriteJSON(w, http.StatusOK, proto.SyncResponse{State: rig.State, Commands: out, PollSeconds: pollSeconds})
}

// finishedAfter reports whether any of cmds has an answer already.
func finishedAfter(cmds []*cmdRecord) bool {
	for _, c := range cmds {
		if c.State == "ok" || c.State == "failed" {
			return true
		}
	}
	return false
}
