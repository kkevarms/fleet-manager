package minerconfig

import (
	"fmt"
	"regexp"
	"strings"
	"text/template"
	"text/template/parse"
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
	return bareFileRe.MatchString(name) && !strings.Contains(name, "..") && !reservedName(name)
}

// reservedName is true for Windows device names (CON, NUL, COM1 ...), which
// Windows treats as devices whatever folder or extension they are given.
func reservedName(name string) bool {
	base := name
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	switch b := strings.ToUpper(base); b {
	case "CON", "PRN", "AUX", "NUL":
		return true
	default:
		return len(b) == 4 && (strings.HasPrefix(b, "COM") || strings.HasPrefix(b, "LPT")) && b[3] >= '0' && b[3] <= '9'
	}
}

// scriptExts are launchers whose arguments a shell or script host re-parses
// (a batch file runs through cmd.exe, where '&' or '%' in a wallet or worker
// name would be a command). A miner must be a real executable.
var scriptExts = []string{".bat", ".cmd", ".com", ".lnk", ".ps1", ".vbs", ".vbe", ".js", ".jse", ".wsf", ".wsh", ".scr", ".pif"}

func validBinaryName(name string) bool {
	if !ValidBareFileName(name) {
		return false
	}
	lower := strings.ToLower(name)
	for _, ext := range scriptExts {
		if strings.HasSuffix(lower, ext) {
			return false
		}
	}
	return true
}

const (
	maxTemplateLen = 1024
	maxTemplates   = 64
)

// requiredFields are the flight-sheet inputs a template always uses, i.e. the
// ones referenced outside any {{if}} / {{with}}. A template may also only
// substitute fields: no functions, variables, loops or sub-templates, so a
// profile cannot compute anything, only place values.
func requiredFields(tmpl string, into map[string]bool) error {
	t, err := template.New("").Parse(tmpl)
	if err != nil {
		return fmt.Errorf("bad template %q: %w", truncateStr(tmpl, 60), err)
	}
	if t.Tree == nil || t.Tree.Root == nil {
		return nil
	}
	return walkTemplate(t.Tree.Root, true, into)
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// fieldName turns a parsed field reference into the flight-sheet field name,
// or "" if it is not one the engine provides.
func fieldName(f *parse.FieldNode) string {
	switch strings.Join(f.Ident, ".") {
	case "Algo":
		return "algo"
	case "PoolURL":
		return "pool_url"
	case "Worker":
		return "worker"
	case "Wallet.Primary":
		return "wallet.primary"
	case "Wallet.Secondary":
		return "wallet.secondary"
	case "Wallet.AccessToken":
		return "wallet.access_token"
	}
	return ""
}

// singleField checks that a pipeline is exactly one field reference.
func singleField(p *parse.PipeNode) (*parse.FieldNode, error) {
	if len(p.Decl) != 0 || len(p.Cmds) != 1 || len(p.Cmds[0].Args) != 1 {
		return nil, fmt.Errorf("a template may only insert a field, not compute with it")
	}
	f, ok := p.Cmds[0].Args[0].(*parse.FieldNode)
	if !ok || fieldName(f) == "" {
		return nil, fmt.Errorf("unknown template field %q (use .Algo .PoolURL .Worker .Wallet.Primary .Wallet.Secondary .Wallet.AccessToken)", p.String())
	}
	return f, nil
}

func walkTemplate(n parse.Node, unconditional bool, req map[string]bool) error {
	switch n := n.(type) {
	case *parse.ListNode:
		if n == nil {
			return nil
		}
		for _, c := range n.Nodes {
			if err := walkTemplate(c, unconditional, req); err != nil {
				return err
			}
		}
	case *parse.TextNode:
	case *parse.ActionNode:
		f, err := singleField(n.Pipe)
		if err != nil {
			return err
		}
		if unconditional {
			req[fieldName(f)] = true
		}
	case *parse.IfNode:
		if _, err := singleField(n.Pipe); err != nil {
			return err
		}
		if err := walkTemplate(n.List, false, req); err != nil {
			return err
		}
		if n.ElseList != nil {
			return walkTemplate(n.ElseList, false, req)
		}
	default:
		return fmt.Errorf("template construct %q is not allowed (only {{.Field}} and {{if .Field}}…{{end}})", n.String())
	}
	return nil
}

// Validate checks a profile before it is allowed into a Registry.
func (p MinerProfile) Validate() error {
	if !profileIDRe.MatchString(p.ID) || reservedName(p.ID) {
		return fmt.Errorf("profile id %q: want 1-48 chars of a-z, 0-9, '-' or '_', starting with a letter or digit, and not a reserved device name", p.ID)
	}
	if strings.TrimSpace(p.DisplayName) == "" {
		return fmt.Errorf("profile %s: display_name is required", p.ID)
	}
	req := map[string]bool{}
	switch p.Invocation {
	case "cli_args":
		if !validBinaryName(p.Binary) {
			return fmt.Errorf("profile %s: binary %q must be a plain executable file name (no directories, not a script such as .bat or .sh)", p.ID, p.Binary)
		}
		if p.ConfigFile != "" || len(p.ConfigPatchTemplate) != 0 || p.RequiresAccessToken {
			return fmt.Errorf("profile %s: config_file settings do not belong in a cli_args profile", p.ID)
		}
		if len(p.ArgsTemplate) == 0 || len(p.ArgsTemplate) > maxTemplates {
			return fmt.Errorf("profile %s: args_template must have 1-%d entries", p.ID, maxTemplates)
		}
		for _, tmpl := range p.ArgsTemplate {
			if len(tmpl) > maxTemplateLen {
				return fmt.Errorf("profile %s: an args template is longer than %d bytes", p.ID, maxTemplateLen)
			}
			if err := requiredFields(tmpl, req); err != nil {
				return fmt.Errorf("profile %s: %w", p.ID, err)
			}
		}
	case "config_file":
		if !ValidBareFileName(p.ConfigFile) {
			return fmt.Errorf("profile %s: config_file %q must be a plain file name (no directories)", p.ID, p.ConfigFile)
		}
		if p.Binary != "" || len(p.ArgsTemplate) != 0 {
			return fmt.Errorf("profile %s: binary and args_template do not belong in a config_file profile", p.ID)
		}
		if len(p.ConfigPatchTemplate) == 0 || len(p.ConfigPatchTemplate) > maxTemplates {
			return fmt.Errorf("profile %s: config_patch_template must have 1-%d entries", p.ID, maxTemplates)
		}
		for key, tmpl := range p.ConfigPatchTemplate {
			if key == "" || strings.HasPrefix(key, ".") || strings.HasSuffix(key, ".") || strings.Contains(key, "..") || len(key) > 128 {
				return fmt.Errorf("profile %s: bad config key %q", p.ID, key)
			}
			if len(tmpl) > maxTemplateLen {
				return fmt.Errorf("profile %s: a config template is longer than %d bytes", p.ID, maxTemplateLen)
			}
			if err := requiredFields(tmpl, req); err != nil {
				return fmt.Errorf("profile %s: %w", p.ID, err)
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

// RequiredInputs lists the flight-sheet fields this profile cannot do without
// (those its templates always use), in a fixed order.
func (p MinerProfile) RequiredInputs() []string {
	req := map[string]bool{}
	for _, t := range p.ArgsTemplate {
		requiredFields(t, req)
	}
	for _, t := range p.ConfigPatchTemplate {
		requiredFields(t, req)
	}
	var out []string
	for _, name := range []string{"algo", "pool_url", "worker", "wallet.primary", "wallet.secondary", "wallet.access_token"} {
		if req[name] {
			out = append(out, name)
		}
	}
	return out
}

// UsedInputs lists every flight-sheet field the profile's templates mention,
// whether they always use it or only when it is filled in. A caller that keeps
// a flight sheet around (the agent, to start a miner again after a restart)
// can drop the rest: a secret the miner never reads has no reason to be stored.
func (p MinerProfile) UsedInputs() map[string]bool {
	used := map[string]bool{}
	add := func(tmpl string) {
		t, err := template.New("").Parse(tmpl)
		if err != nil || t.Tree == nil || t.Tree.Root == nil {
			return
		}
		collectFields(t.Tree.Root, used)
	}
	for _, tmpl := range p.ArgsTemplate {
		add(tmpl)
	}
	for _, tmpl := range p.ConfigPatchTemplate {
		add(tmpl)
	}
	return used
}

func collectFields(n parse.Node, into map[string]bool) {
	switch n := n.(type) {
	case *parse.ListNode:
		if n == nil {
			return
		}
		for _, c := range n.Nodes {
			collectFields(c, into)
		}
	case *parse.ActionNode:
		if f, err := singleField(n.Pipe); err == nil {
			into[fieldName(f)] = true
		}
	case *parse.IfNode:
		if f, err := singleField(n.Pipe); err == nil {
			into[fieldName(f)] = true
		}
		collectFields(n.List, into)
		if n.ElseList != nil {
			collectFields(n.ElseList, into)
		}
	}
}

func (in RenderInput) get(name string) string {
	switch name {
	case "algo":
		return in.Algo
	case "pool_url":
		return in.PoolURL
	case "worker":
		return in.Worker
	case "wallet.primary":
		return in.Wallet.Primary
	case "wallet.secondary":
		return in.Wallet.Secondary
	case "wallet.access_token":
		return in.Wallet.AccessToken
	}
	return ""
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
