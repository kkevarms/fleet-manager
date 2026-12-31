package proto

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"
)

func goodCode() JoinCode {
	return JoinCode{V: 1, Hub: "https://192.168.1.10:9500", FP: strings.Repeat("ab", 32), Token: "abcdefghijklmnopqrstuv"}
}

func TestJoinCodeRoundTrip(t *testing.T) {
	c := goodCode()
	got, err := ParseJoinCode(c.Encode())
	if err != nil || got != c {
		t.Fatalf("round trip: %+v, %v", got, err)
	}
	// copy-paste noise
	for _, wrap := range []string{" %s\n", `"%s"`, "'%s'", "\t%s  "} {
		if got, err := ParseJoinCode(strings.ReplaceAll(wrap, "%s", c.Encode())); err != nil || got != c {
			t.Errorf("wrapped %q: %+v, %v", wrap, got, err)
		}
	}
}

func TestJoinCodeRejectsAnythingMalformed(t *testing.T) {
	enc := func(json string) string { return "FM1." + base64.RawURLEncoding.EncodeToString([]byte(json)) }
	bad := map[string]string{
		"empty":            "",
		"no prefix":        strings.TrimPrefix(goodCode().Encode(), "FM1."),
		"wrong prefix":     "FM2." + strings.TrimPrefix(goodCode().Encode(), "FM1."),
		"not base64":       "FM1.%%%%",
		"not json":         enc("hello"),
		"cut short":        goodCode().Encode()[:40],
		"http not https":   enc(`{"v":1,"hub":"http://192.168.1.10:9500","fp":"` + strings.Repeat("ab", 32) + `","token":"abcdefghijklmnopqrstuv"}`),
		"hub with creds":   enc(`{"v":1,"hub":"https://u:p@192.168.1.10:9500","fp":"` + strings.Repeat("ab", 32) + `","token":"abcdefghijklmnopqrstuv"}`),
		"hub with path":    enc(`{"v":1,"hub":"https://192.168.1.10:9500/x","fp":"` + strings.Repeat("ab", 32) + `","token":"abcdefghijklmnopqrstuv"}`),
		"hub with query":   enc(`{"v":1,"hub":"https://h:1?x=1","fp":"` + strings.Repeat("ab", 32) + `","token":"abcdefghijklmnopqrstuv"}`),
		"no host":          enc(`{"v":1,"hub":"https://","fp":"` + strings.Repeat("ab", 32) + `","token":"abcdefghijklmnopqrstuv"}`),
		"short fp":         enc(`{"v":1,"hub":"https://h:1","fp":"abcd","token":"abcdefghijklmnopqrstuv"}`),
		"uppercase fp":     enc(`{"v":1,"hub":"https://h:1","fp":"` + strings.Repeat("AB", 32) + `","token":"abcdefghijklmnopqrstuv"}`),
		"short token":      enc(`{"v":1,"hub":"https://h:1","fp":"` + strings.Repeat("ab", 32) + `","token":"abc"}`),
		"token with space": enc(`{"v":1,"hub":"https://h:1","fp":"` + strings.Repeat("ab", 32) + `","token":"abcdefghijklmnopqrstu v"}`),
		"wrong version":    enc(`{"v":2,"hub":"https://h:1","fp":"` + strings.Repeat("ab", 32) + `","token":"abcdefghijklmnopqrstuv"}`),
		"huge":             "FM1." + strings.Repeat("A", 5000),
	}
	for name, code := range bad {
		if _, err := ParseJoinCode(code); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestFingerprint(t *testing.T) {
	der := []byte("not really a certificate")
	fp := Fingerprint(der)
	if !fpRe.MatchString(fp) {
		t.Fatalf("fingerprint %q is not 64 lowercase hex", fp)
	}
	if !FingerprintMatches(der, fp) || FingerprintMatches([]byte("other"), fp) || FingerprintMatches(der, strings.ToUpper(fp)) {
		t.Error("FingerprintMatches is wrong")
	}
}

func TestPairingCode(t *testing.T) {
	key := strings.Repeat("k", 43)
	code := PairingCode(key)
	if len(code) != 7 || code[3] != '-' || code != strings.ToUpper(code) {
		t.Fatalf("pairing code %q is not XXX-XXX", code)
	}
	if PairingCode(key) != code {
		t.Error("a pairing code must not change")
	}
	if PairingCode(strings.Repeat("j", 43)) == code {
		t.Error("two different keys show the same code")
	}
	// the hub keeps only a SHA-256 of the key and must reach the same code
	sum := sha256.Sum256([]byte(key))
	if got := PairingCodeFromDigest(hex.EncodeToString(sum[:])); got != code {
		t.Errorf("hub side = %q, rig side = %q", got, code)
	}
	if PairingCodeFromDigest("ab") != "" {
		t.Error("a truncated digest should give no code")
	}
}
