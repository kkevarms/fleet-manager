package main

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

func randomBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// no randomness means no safe way to continue
		panic(fmt.Sprintf("reading random bytes: %v", err))
	}
	return b
}

// randomToken is n random bytes as URL-safe base64.
func randomToken(n int) string { return base64.RawURLEncoding.EncodeToString(randomBytes(n)) }

// hashHex is the SHA-256 of s in hex. Enrollment tokens, rig keys and the setup
// code are random and high-entropy, so a fast hash is the right way to store
// them (a leaked hub.json then does not hand out working credentials).
func hashHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// hashEqual compares two hex digests in constant time.
func hashEqual(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// ---- admin password ----------------------------------------------------------

// defaultPBKDF2Iterations is OWASP's 2023 figure for PBKDF2-HMAC-SHA256.
const defaultPBKDF2Iterations = 600_000

// pbkdf2Iterations is what new credentials use; only tests lower it.
var pbkdf2Iterations = defaultPBKDF2Iterations

const (
	minPasswordLen = 12
	maxPasswordLen = 256
)

type adminCred struct {
	Salt string `json:"salt"` // base64
	Hash string `json:"hash"` // base64
	Iter int    `json:"iter"`
}

func derive(password string, salt []byte, iter int) ([]byte, error) {
	return pbkdf2.Key(sha256.New, password, salt, iter, 32)
}

func newAdminCred(password string) (*adminCred, error) {
	salt := randomBytes(16)
	key, err := derive(password, salt, pbkdf2Iterations)
	if err != nil {
		return nil, err
	}
	return &adminCred{
		Salt: base64.StdEncoding.EncodeToString(salt),
		Hash: base64.StdEncoding.EncodeToString(key),
		Iter: pbkdf2Iterations,
	}, nil
}

func (c *adminCred) verify(password string) bool {
	if c == nil || c.Iter <= 0 {
		return false
	}
	salt, err1 := base64.StdEncoding.DecodeString(c.Salt)
	want, err2 := base64.StdEncoding.DecodeString(c.Hash)
	if err1 != nil || err2 != nil {
		return false
	}
	got, err := derive(password, salt, c.Iter)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

func checkPassword(pw string) error {
	if len(pw) < minPasswordLen {
		return fmt.Errorf("choose a password of at least %d characters", minPasswordLen)
	}
	if len(pw) > maxPasswordLen {
		return fmt.Errorf("that password is too long (max %d characters)", maxPasswordLen)
	}
	return nil
}

// ---- setup code --------------------------------------------------------------

// The setup code proves that whoever is setting the hub up can read its
// console or files. 12 characters from 31 (no 0/O/1/I/L to misread) is about
// 59 bits, and attempts are throttled.
const setupAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"

func newSetupCode() string {
	var b strings.Builder
	for i := 0; i < 12; i++ {
		if i > 0 && i%4 == 0 {
			b.WriteByte('-')
		}
		// rejection sampling keeps the choice unbiased
		for {
			x := randomBytes(1)[0]
			if int(x) < 256-256%len(setupAlphabet) {
				b.WriteByte(setupAlphabet[int(x)%len(setupAlphabet)])
				break
			}
		}
	}
	return b.String()
}

func normalizeSetupCode(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	s = strings.NewReplacer("-", "", " ", "").Replace(s)
	return s
}

// newSetupSecret stores a setup code the way a password is stored (salted,
// slow). The code has only about 59 bits, so a bare SHA-256 in a leaked
// hub.json could be ground through offline.
func newSetupSecret(code string) (*adminCred, error) { return newAdminCred(normalizeSetupCode(code)) }

func (c *adminCred) verifySetupCode(code string) bool { return c.verify(normalizeSetupCode(code)) }

// ---- throttling --------------------------------------------------------------

// throttle slows down guessing. A try is counted the moment it starts, before
// the slow password hash runs, so a burst of parallel requests cannot all slip
// past the limit; forgive() takes a try back once it turned out to be right.
// The key (a client address) is locked out for longer after each try beyond a
// few, and a generous global cap stops guessing spread across many addresses.
// Each purpose (signing in, joining) has its own throttle, so a flood of wrong
// passwords cannot keep a rig from joining, and a join cannot reset sign-in.
type throttle struct {
	mu     sync.Mutex
	now    func() time.Time
	byKey  map[string]*attempts
	global attempts
}

type attempts struct {
	fails int
	last  time.Time
	until time.Time
}

const (
	freeAttempts   = 5
	baseLockout    = 30 * time.Second
	maxLockout     = 15 * time.Minute
	forgetAfter    = 30 * time.Minute
	globalTries    = 300 // in 10 minutes, across all addresses
	globalLockout  = 30 * time.Second
	maxThrottleKey = 10000
)

func newThrottle() *throttle {
	return &throttle{now: time.Now, byKey: map[string]*attempts{}}
}

// attempt reports whether key may try now (and counts the try), or how long to
// wait.
func (t *throttle) attempt(key string) (bool, time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	if now.Before(t.global.until) {
		return false, t.global.until.Sub(now)
	}
	if a, ok := t.byKey[key]; ok && now.Before(a.until) {
		return false, a.until.Sub(now)
	}

	if now.Sub(t.global.last) > 10*time.Minute {
		t.global.fails = 0
	}
	t.global.fails++
	t.global.last = now
	if t.global.fails >= globalTries {
		t.global.until = now.Add(globalLockout)
		t.global.fails = 0
	}

	if _, known := t.byKey[key]; !known && len(t.byKey) >= maxThrottleKey {
		for k, a := range t.byKey {
			if now.Sub(a.last) > forgetAfter {
				delete(t.byKey, k)
			}
		}
		if len(t.byKey) >= maxThrottleKey {
			return true, 0 // under a flood from many addresses the global cap is what protects us
		}
	}
	a := t.byKey[key]
	if a == nil {
		a = &attempts{}
		t.byKey[key] = a
	}
	if now.Sub(a.last) > forgetAfter {
		a.fails = 0
	}
	a.fails++
	a.last = now
	// This try goes ahead; from the fifth on, the next one has to wait, for
	// longer each time. (Counting here and not after the password check is what
	// stops a burst of parallel tries from all getting through.)
	if a.fails >= freeAttempts {
		lock := baseLockout << uint(min(a.fails-freeAttempts, 10))
		if lock > maxLockout {
			lock = maxLockout
		}
		a.until = now.Add(lock)
	}
	return true, 0
}

// forgive undoes the counting for key: the try was right.
func (t *throttle) forgive(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.byKey, key)
	if t.global.fails > 0 {
		t.global.fails--
	}
}

// clientKey identifies the caller for throttling: the address of the TCP peer
// (an IPv6 peer by its /64, since one machine can use billions of addresses in
// it; a zone such as %eth0 is dropped, an IPv4-mapped address counts as IPv4).
// Forwarding headers are deliberately ignored, since anyone can forge them.
func clientKey(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	addr = addr.WithZone("").Unmap()
	if addr.Is6() {
		if p, err := addr.Prefix(64); err == nil {
			return p.String()
		}
	}
	return addr.String()
}

// peerAddr is the caller's real address, for the owner to see and for the log.
// (clientKey is for throttling only: for IPv6 it is a whole /64.)
func peerAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ---- sessions ----------------------------------------------------------------

const (
	sessionIdle = 12 * time.Hour // since the owner last did something (watching does not count)
	sessionMax  = 7 * 24 * time.Hour
	maxSessions = 200
)

type session struct {
	epoch    string
	created  time.Time
	lastSeen time.Time
}

// sessionStore keeps dashboard sign-ins in memory: a hub restart signs everyone
// out, which is fine for a home dashboard. A session also dies when the admin
// credential changes (its epoch no longer matches).
type sessionStore struct {
	mu  sync.Mutex
	now func() time.Time
	m   map[string]*session
}

func newSessionStore() *sessionStore {
	return &sessionStore{now: time.Now, m: map[string]*session{}}
}

func (s *sessionStore) create(epoch string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for id, v := range s.m {
		if s.expired(v, now) {
			delete(s.m, id)
		}
	}
	for len(s.m) >= maxSessions { // drop the oldest
		var oldest string
		for id, v := range s.m {
			if oldest == "" || v.lastSeen.Before(s.m[oldest].lastSeen) {
				oldest = id
			}
		}
		delete(s.m, oldest)
	}
	id := randomToken(32)
	s.m[id] = &session{epoch: epoch, created: now, lastSeen: now}
	return id
}

func (s *sessionStore) expired(v *session, now time.Time) bool {
	return now.Sub(v.lastSeen) > sessionIdle || now.Sub(v.created) > sessionMax
}

// valid reports whether id is a live session for the current credential. touch
// says the request was something the owner did (a click), which keeps the
// session from going idle; the page's own background polling does not.
func (s *sessionStore) valid(id, epoch string, touch bool) bool {
	if id == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[id]
	if !ok {
		return false
	}
	now := s.now()
	if s.expired(v, now) || !hashEqual(v.epoch, epoch) {
		delete(s.m, id)
		return false
	}
	if touch {
		v.lastSeen = now
	}
	return true
}

func (s *sessionStore) destroy(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, id)
}
