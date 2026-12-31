package minerconfig

import (
	"fmt"
	"regexp"
	"strings"
	"text/template"
	"unicode"
	"unicode/utf8"
)

// Profiles (bundled or uploaded) and flight-sheet values are untrusted input:
// a profile id and file names become path components, and flight-sheet values
// become argv entries and config-file values. These checks are what keeps a
// hostile or merely sloppy profile/request inside the miner's own directory.

var (
	profileIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)
	// bareFileRe is deliberately narrower than "what the OS allows": no path
	// separators, no drive colons, no leading dot or dash, no spaces.
	bareFileRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
	repoRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
)

// ValidBareFileName reports whether name is a single plain file name that is
// safe to join onto a directory.
func ValidBareFileName(name string) bool {
	return bareFileRe.MatchString(name) && !strings.Contains(name, "..")
}

// Validate checks a profile before it is allowed into a Registry.
func (p MinerProfile) Validate() error {
	if !profileIDRe.MatchString(p.ID) {
		return fmt.Errorf("profile id %q: want 1-48 chars of a-z, 0-9, '-' or '_', starting with a letter or digit", p.ID)
	}
	if strings.TrimSpace(p.DisplayName) == "" {
		return fmt.Errorf("profile %s: display_name is required", p.ID)
	}
	switch p.Invocation {
	case "cli_args":
		if !ValidBareFileName(p.Binary) {
			return fmt.Errorf("profile %s: binary %q must be a plain file name (no directories) for a cli_args miner", p.ID, p.Binary)
		}
		if len(p.ArgsTemplate) == 0 {
			return fmt.Errorf("profile %s: args_template is empty", p.ID)
		}
		for _, tmpl := range p.ArgsTemplate {
			if _, err := template.New("").Parse(tmpl); err != nil {
				return fmt.Errorf("profile %s: bad args template %q: %w", p.ID, tmpl, err)
			}
		}
	case "config_file":
		if !ValidBareFileName(p.ConfigFile) {
			return fmt.Errorf("profile %s: config_file %q must be a plain file name (no directories)", p.ID, p.ConfigFile)
		}
		if len(p.ConfigPatchTemplate) == 0 {
			return fmt.Errorf("profile %s: config_patch_template is empty", p.ID)
		}
		for key, tmpl := range p.ConfigPatchTemplate {
			if key == "" || strings.HasPrefix(key, ".") || strings.HasSuffix(key, ".") || strings.Contains(key, "..") {
				return fmt.Errorf("profile %s: bad config key %q", p.ID, key)
			}
			if _, err := template.New("").Parse(tmpl); err != nil {
				return fmt.Errorf("profile %s: bad config template for %q: %w", p.ID, key, err)
			}
		}
	default:
		return fmt.Errorf("profile %s: unknown invocation %q (want cli_args or config_file)", p.ID, p.Invocation)
	}
	if u := p.Update; u != nil {
		switch u.Source {
		case "manual":
		case "github_releases":
			if !repoRe.MatchString(u.Repo) {
				return fmt.Errorf("profile %s: update repo %q must look like owner/name", p.ID, u.Repo)
			}
		default:
			return fmt.Errorf("profile %s: unknown update source %q", p.ID, u.Source)
		}
	}
	return nil
}

// Input limits for flight-sheet values. Generous for real data (a qli access
// token is a JWT of roughly 1 KB), small enough to refuse junk.
const (
	maxAlgoLen   = 64
	maxPoolLen   = 512
	maxWorkerLen = 128
	maxWalletLen = 256
	maxTokenLen  = 4096
)

func checkField(name, v string, max int, required bool) error {
	if v == "" {
		if required {
			return fmt.Errorf("%s is required", name)
		}
		return nil
	}
	if len(v) > max {
		return fmt.Errorf("%s is too long (max %d bytes)", name, max)
	}
	if !utf8.ValidString(v) {
		return fmt.Errorf("%s is not valid UTF-8", name)
	}
	for _, r := range v {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return fmt.Errorf("%s must not contain spaces, newlines or control characters", name)
		}
	}
	// Every value lands in its own argv entry or config value, but a value
	// starting with '-' can still be read as a flag by the miner's own option
	// parser. No real wallet, pool, algo or worker name starts with one.
	if v[0] == '-' {
		return fmt.Errorf("%s must not start with '-'", name)
	}
	return nil
}

// Validate rejects values that are malformed or could be read as extra
// command-line flags. It does not judge whether a wallet or pool is real.
func (in RenderInput) Validate() error {
	for _, f := range []struct {
		name string
		v    string
		max  int
	}{
		{"algo", in.Algo, maxAlgoLen},
		{"pool_url", in.PoolURL, maxPoolLen},
		{"worker", in.Worker, maxWorkerLen},
		{"wallet.primary", in.Wallet.Primary, maxWalletLen},
		{"wallet.secondary", in.Wallet.Secondary, maxWalletLen},
		{"wallet.access_token", in.Wallet.AccessToken, maxTokenLen},
	} {
		if err := checkField(f.name, f.v, f.max, false); err != nil {
			return err
		}
	}
	return nil
}
