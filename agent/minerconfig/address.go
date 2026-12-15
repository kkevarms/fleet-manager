// Shape checks only: prefix, length, and charset. None of these verify a
// checksum — no checksum algorithm has been confirmed for any of these
// coins, so a string can pass this check and still be wrong. Treat a pass
// as "plausible", not "valid".
//
// There are thousands of coins; we can't hand-write a regex for each one
// before someone adds that coin's miner. CoinShapes starts with only the
// handful confirmed against real data, and DeriveShape lets the editor
// learn a new one from a single real address the user pastes in — marked
// Derived so it's never confused with a confirmed shape.
package minerconfig

import (
	"fmt"
	"regexp"
)

type CoinShape struct {
	Symbol  string
	Regex   *regexp.Regexp
	Derived bool   // true if guessed from one example, not from a spec
	Note    string // set when Derived
}

type AddressCheck struct {
	Plausible bool
	Reason    string // set when Plausible is false
}

// CoinShapes is seeded only with shapes confirmed against Kevin's real
// launcher/config data (oz_ncu_run.sh, qli appsettings.json) — not guessed.
var CoinShapes = map[string]CoinShape{
	"QUBIC": {
		Symbol: "QUBIC",
		Regex:  regexp.MustCompile(`^[A-Z]{60}$`),
	},
	"PEARL": {
		Symbol: "PEARL",
		Regex:  regexp.MustCompile(`^prl1[a-z0-9]{55,65}$`),
	},
	"QUANTUS": {
		Symbol: "QUANTUS",
		Regex:  regexp.MustCompile(`^qz[A-Za-z0-9]{45,55}$`),
	},
}

func CheckAddress(coin, address string) AddressCheck {
	shape, ok := CoinShapes[coin]
	if !ok {
		return AddressCheck{Plausible: false, Reason: "no known shape for coin: " + coin + " — paste one real address to derive one"}
	}
	if shape.Regex.MatchString(address) {
		return AddressCheck{Plausible: true}
	}
	reason := "doesn't match the known " + coin + " address shape (prefix/length/charset) — this is a shape check, not a checksum"
	if shape.Derived {
		reason += " [shape itself is only a guess from one example, not confirmed]"
	}
	return AddressCheck{Plausible: false, Reason: reason}
}

// classify picks the narrowest common charset bucket that fits body.
func classify(body string) string {
	upper := regexp.MustCompile(`^[A-Z]+$`)
	lowerDigit := regexp.MustCompile(`^[a-z0-9]+$`)
	digit := regexp.MustCompile(`^[0-9]+$`)
	alnum := regexp.MustCompile(`^[A-Za-z0-9]+$`)
	switch {
	case digit.MatchString(body):
		return "0-9"
	case upper.MatchString(body):
		return "A-Z"
	case lowerDigit.MatchString(body):
		return "a-z0-9"
	case alnum.MatchString(body):
		return "A-Za-z0-9"
	default:
		return "A-Za-z0-9!-~" // loose fallback; still anchored to the example's length
	}
}

func isLowerAlpha(b byte) bool { return b >= 'a' && b <= 'z' }

// DeriveShape guesses a CoinShape from exactly one real address, the same
// way the leading-literal-prefix pattern was spotted by hand for Pearl
// ("prl1...") and Quantus ("qz...") before those were confirmed. It is
// deliberately conservative: exact length from the one example (no
// tolerance invented), and a literal prefix is only assumed when the
// string starts with a short run of lowercase letters (optionally one
// trailing digit, the bech32-style version digit) long enough to leave a
// real body behind it.
func DeriveShape(symbol, example string) (CoinShape, error) {
	if len(example) < 8 {
		return CoinShape{}, fmt.Errorf("example %q too short to derive a shape from safely", example)
	}
	i := 0
	for i < len(example) && i < 6 && isLowerAlpha(example[i]) {
		i++
	}
	if i > 0 && i < len(example) && example[i] >= '0' && example[i] <= '9' {
		i++
	}
	prefix := ""
	if i >= 2 && i < len(example)-10 {
		prefix = example[:i]
	}
	body := example[len(prefix):]
	charset := classify(body)
	pattern := "^" + regexp.QuoteMeta(prefix) + "[" + charset + "]{" + fmt.Sprint(len(body)) + "}$"
	re, err := regexp.Compile(pattern)
	if err != nil {
		return CoinShape{}, err
	}
	return CoinShape{
		Symbol:  symbol,
		Regex:   re,
		Derived: true,
		Note:    fmt.Sprintf("derived from one example (%s) — exact length only, no checksum, unverified", example),
	}, nil
}
