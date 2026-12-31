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

// pbkdf2Iterations is OWASP's 2023 figure for PBKDF2-HMAC-SHA256. Tests lower it.
var pbkdf2Iterations = 600_000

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

func setupCodeHash(code string) string { return hashHex(normalizeSetupCode(code)) }

// ---- throttling --------------------------------------------------------------

// throttle slows down guessing: the key (a client address) is locked out for
// longer after each failure beyond a few, and a global cap stops guessing
// spread across many addresses.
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
	globalFails    = 60
	globalLockout  = time.Minute
	maxThrottleKey = 10000
)

func newThrottle() *throttle {
	return &throttle{now: time.Now, byKey: map[string]*attempts{}}
}

// allow reports whether key may try now, or how long to wait.
func (t *throttle) allow(key string) (bool, time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	if now.Before(t.global.until) {
		return false, t.global.until.Sub(now)
	}
	if a, ok := t.byKey[key]; ok && now.Before(a.until) {
		return false, a.until.Sub(now)
	}
	return true, 0
}

func (t *throttle) failed(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()

	if now.Sub(t.global.last) > 10*time.Minute {
		t.global.fails = 0
	}
	t.global.fails++
	t.global.last = now
	if t.global.fails >= globalFails {
		t.global.until = now.Add(globalLockout)
		t.global.fails = 0
	}

	if len(t.byKey) >= maxThrottleKey {
		for k, a := range t.byKey {
			if now.Sub(a.last) > forgetAfter {
				delete(t.byKey, k)
			}
		}
		if len(t.byKey) >= maxThrottleKey {
			return // under a flood from many addresses the global cap is what protects us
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
	if a.fails > freeAttempts {
		lock := baseLockout << uint(min(a.fails-freeAttempts-1, 10))
		if lock > maxLockout {
			lock = maxLockout
		}
		a.until = now.Add(lock)
	}
}

func (t *throttle) succeeded(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.byKey, key)
}

// clientKey identifies the caller for throttling: the address of the TCP peer.
// Forwarding headers are deliberately ignored, since anyone can forge them.
func clientKey(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ---- sessions ----------------------------------------------------------------

const (
	sessionIdle = 12 * time.Hour
	sessionMax  = 30 * 24 * time.Hour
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

func (s *sessionStore) valid(id, epoch string) bool {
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
	v.lastSeen = now
	return true
}

func (s *sessionStore) destroy(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, id)
}
