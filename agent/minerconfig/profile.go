// Miner behavior lives as data (a MinerProfile), not as a Go switch case, so
// a miner we don't know yet — a user's own build, or one off some coin's
// GitHub — is supported by writing/uploading a profile, not by shipping new
// agent code.
package minerconfig

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/template"
)

type UpdateSource struct {
	Source string `json:"source"`         // "github_releases" | "manual"
	Repo   string `json:"repo,omitempty"` // "owner/name", github_releases only
	// AssetPattern maps an OS key ("linux","windows","hiveos",...) to the
	// release asset filename, with "{version}" substituted at check time.
	AssetPattern map[string]string `json:"asset_pattern,omitempty"`
}

type MinerProfile struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Invocation  string `json:"invocation"` // "cli_args" | "config_file"

	// cli_args mode: each entry is a text/template string rendered against
	// a RenderInput. A dual-wallet miner (e.g. WildRig-Multi's Pearl+NOCK
	// mode) expresses that with a plain {{if .Wallet.Secondary}} inside the
	// relevant entry — no special-cased Go field for it.
	ArgsTemplate []string `json:"args_template,omitempty"`

	// Binary is the executable's file name (never a path) inside this miner's
	// own install directory, <data dir>/miners/<id>/. The agent only ever
	// launches that file; a request can no longer name an arbitrary
	// executable. On Windows ".exe" is appended when the name has no extension.
	Binary string `json:"binary,omitempty"`

	// config_file mode: dotted-key -> template string, patched into the
	// miner's own config file rather than passed as flags.
	// ConfigFile is a bare file name inside the same install directory.
	ConfigFile          string            `json:"config_file,omitempty"`
	ConfigPatchTemplate map[string]string `json:"config_patch_template,omitempty"`
	RequiresAccessToken bool              `json:"requires_access_token,omitempty"`

	Update *UpdateSource `json:"update,omitempty"`
}

type RenderInput struct {
	Algo    string
	PoolURL string
	Worker  string
	Wallet  Wallet
}

type Result struct {
	Mode        string            `json:"mode"` // "config_file" | "cli_args"
	ConfigFile  string            `json:"config_file,omitempty"`
	ConfigPatch map[string]string `json:"config_patch,omitempty"`
	Args        []string          `json:"args,omitempty"`
}

func renderTemplate(tmpl string, in RenderInput) (string, error) {
	t, err := template.New("").Parse(tmpl)
	if err != nil {
		return "", fmt.Errorf("bad template %q: %w", tmpl, err)
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, in); err != nil {
		return "", fmt.Errorf("executing template %q: %w", tmpl, err)
	}
	return buf.String(), nil
}

func (p MinerProfile) Render(in RenderInput) (Result, error) {
	// A blank value the profile always uses would be written over a working
	// config, or passed to the miner as an empty argument.
	if p.RequiresAccessToken && in.Wallet.AccessToken == "" {
		return Result{}, fmt.Errorf("%s requires a pool-account access token (JWT), not just a wallet address — switching pools means re-authenticating, not just swapping the wallet field", p.DisplayName)
	}
	for _, name := range p.RequiredInputs() {
		if in.get(name) == "" {
			return Result{}, fmt.Errorf("%s needs %s", p.DisplayName, name)
		}
	}
	switch p.Invocation {
	case "config_file":
		patch := make(map[string]string, len(p.ConfigPatchTemplate))
		for key, tmpl := range p.ConfigPatchTemplate {
			v, err := renderTemplate(tmpl, in)
			if err != nil {
				return Result{}, err
			}
			patch[key] = v
		}
		return Result{Mode: "config_file", ConfigFile: p.ConfigFile, ConfigPatch: patch}, nil

	case "cli_args":
		args := make([]string, 0, len(p.ArgsTemplate))
		for _, tmpl := range p.ArgsTemplate {
			v, err := renderTemplate(tmpl, in)
			if err != nil {
				return Result{}, err
			}
			args = append(args, v)
		}
		return Result{Mode: "cli_args", Args: args}, nil
	}
	return Result{}, fmt.Errorf("profile %s: unknown invocation %q (want cli_args or config_file)", p.ID, p.Invocation)
}

//go:embed profiles/*.json
var bundledProfiles embed.FS

const maxProfileBytes = 64 << 10

// parseProfile decodes one profile strictly (a misspelled key is an error, not
// a silently ignored field) and validates it. Nothing reaches a Registry
// without passing through here.
func parseProfile(data []byte) (MinerProfile, error) {
	var p MinerProfile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return MinerProfile{}, err
	}
	if err := p.Validate(); err != nil {
		return MinerProfile{}, err
	}
	return p, nil
}

// Registry holds loaded profiles by id, starting from the bundled set and
// optionally extended with user-uploaded ones.
type Registry struct {
	profiles map[string]MinerProfile
}

func NewRegistry() (*Registry, error) {
	r := &Registry{profiles: map[string]MinerProfile{}}
	entries, err := bundledProfiles.ReadDir("profiles")
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := bundledProfiles.ReadFile(filepath.Join("profiles", e.Name()))
		if err != nil {
			return nil, err
		}
		p, err := parseProfile(data)
		if err != nil {
			return nil, fmt.Errorf("bundled profile %s: %w", e.Name(), err)
		}
		r.profiles[p.ID] = p
	}
	return r, nil
}

// LoadDir adds/overwrites profiles from a directory of user-uploaded JSON
// files — this is how a miner we've never heard of, or a custom build,
// gets onboarded without an agent code change.
//
// One bad file does not hide the good ones: every valid profile is loaded, and
// the returned error (if any) lists each file that was rejected and why.
func (r *Registry) LoadDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var problems []error
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		p, err := loadProfileFile(filepath.Join(dir, e.Name()), e)
		if err != nil {
			problems = append(problems, fmt.Errorf("uploaded profile %s: %w", e.Name(), err))
			continue
		}
		r.profiles[p.ID] = p
	}
	return errors.Join(problems...)
}

func loadProfileFile(path string, e os.DirEntry) (MinerProfile, error) {
	info, err := e.Info()
	if err != nil {
		return MinerProfile{}, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxProfileBytes {
		return MinerProfile{}, fmt.Errorf("not a regular file under %d bytes", maxProfileBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return MinerProfile{}, err
	}
	return parseProfile(data)
}

func (r *Registry) Get(id string) (MinerProfile, bool) {
	p, ok := r.profiles[id]
	return p, ok
}

// All returns every profile, sorted by id so the UI order is stable.
func (r *Registry) All() []MinerProfile {
	out := make([]MinerProfile, 0, len(r.profiles))
	for _, p := range r.profiles {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
