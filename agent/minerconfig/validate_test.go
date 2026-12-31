package minerconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func cliProfile(id, binary string) MinerProfile {
	return MinerProfile{ID: id, DisplayName: "T", Invocation: "cli_args", Binary: binary, ArgsTemplate: []string{"-w", "{{.Wallet.Primary}}"}}
}

func TestBundledProfilesAllValidate(t *testing.T) {
	r, err := NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	if len(r.All()) < 4 {
		t.Fatalf("expected the bundled profiles, got %d", len(r.All()))
	}
	for _, p := range r.All() {
		if err := p.Validate(); err != nil {
			t.Errorf("%s: %v", p.ID, err)
		}
	}
}

func TestProfileIDsAndFileNamesCannotEscapeADirectory(t *testing.T) {
	for _, id := range []string{"", "..", "../x", "a/b", `a\b`, "A", "-x", "x y", "x\x00", ".hidden", strings.Repeat("a", 49), "x:y", "~root"} {
		if err := cliProfile(id, "miner").Validate(); err == nil {
			t.Errorf("profile id %q accepted", id)
		}
	}
	for _, bin := range []string{"", ".", "..", "../sh", "/bin/sh", "a/b", `..\sh`, `C:\x.exe`, "C:x.exe", ".hidden", "a b", "a;b", "a\x00b", "x..y", strings.Repeat("a", 65)} {
		if err := cliProfile("ok", bin).Validate(); err == nil {
			t.Errorf("binary %q accepted", bin)
		}
	}
	for _, bin := range []string{"wildrig-multi", "onezerominer", "xmrig", "SRBMiner-MULTI", "miner.exe", "t-rex", "lolMiner"} {
		if err := cliProfile("ok", bin).Validate(); err != nil {
			t.Errorf("binary %q rejected: %v", bin, err)
		}
	}
	for _, cfg := range []string{"", "../appsettings.json", "/etc/passwd", "sub/x.json", ".."} {
		p := MinerProfile{ID: "ok", DisplayName: "T", Invocation: "config_file", ConfigFile: cfg, ConfigPatchTemplate: map[string]string{"a.b": "{{.Worker}}"}}
		if err := p.Validate(); err == nil {
			t.Errorf("config_file %q accepted", cfg)
		}
	}
}

func TestProfileStructureIsChecked(t *testing.T) {
	cases := map[string]MinerProfile{
		"no display name":     {ID: "ok", Invocation: "cli_args", Binary: "m", ArgsTemplate: []string{"x"}},
		"unknown invocation":  {ID: "ok", DisplayName: "T", Invocation: "shell", Binary: "m"},
		"cli without args":    {ID: "ok", DisplayName: "T", Invocation: "cli_args", Binary: "m"},
		"bad args template":   {ID: "ok", DisplayName: "T", Invocation: "cli_args", Binary: "m", ArgsTemplate: []string{"{{.Wallet.Primary"}},
		"config without keys": {ID: "ok", DisplayName: "T", Invocation: "config_file", ConfigFile: "a.json"},
		"bad config key":      {ID: "ok", DisplayName: "T", Invocation: "config_file", ConfigFile: "a.json", ConfigPatchTemplate: map[string]string{"a..b": "x"}},
		"bad config template": {ID: "ok", DisplayName: "T", Invocation: "config_file", ConfigFile: "a.json", ConfigPatchTemplate: map[string]string{"a": "{{"}},
		"unknown update":      {ID: "ok", DisplayName: "T", Invocation: "cli_args", Binary: "m", ArgsTemplate: []string{"x"}, Update: &UpdateSource{Source: "curl-pipe-sh"}},
		"bad update repo":     {ID: "ok", DisplayName: "T", Invocation: "cli_args", Binary: "m", ArgsTemplate: []string{"x"}, Update: &UpdateSource{Source: "github_releases", Repo: "../../etc/passwd"}},
	}
	for name, p := range cases {
		if err := p.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLoadDirRejectsHostileProfilesAndKeepsTheRest(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	good := `{"id":"mine","display_name":"Mine","invocation":"cli_args","binary":"mine","args_template":["-w","{{.Wallet.Primary}}"]}`

	for name, body := range map[string]string{
		"traversal.json": `{"id":"../x","display_name":"X","invocation":"cli_args","binary":"x","args_template":["a"]}`,
		"abs-bin.json":   `{"id":"x","display_name":"X","invocation":"cli_args","binary":"/bin/sh","args_template":["a"]}`,
		"old-field.json": `{"id":"x","display_name":"X","invocation":"cli_args","binary":"x","binary_path":"/bin/sh","args_template":["a"]}`,
		"junk.json":      `not json`,
	} {
		write(name, body)
		r, _ := NewRegistry()
		if err := r.LoadDir(dir); err == nil {
			t.Errorf("%s: LoadDir accepted it", name)
		}
		os.Remove(filepath.Join(dir, name))
	}

	write("good.json", good)
	r, _ := NewRegistry()
	if err := r.LoadDir(dir); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Get("mine"); !ok {
		t.Error("a valid uploaded profile was not loaded")
	}

	// large files are refused before being read
	write("big.json", `{"id":"big","pad":"`+strings.Repeat("a", maxProfileBytes)+`"}`)
	if err := r.LoadDir(dir); err == nil {
		t.Error("an oversized profile file was accepted")
	}
}

func TestRenderInputValidation(t *testing.T) {
	ok := RenderInput{Algo: "pearlhash", PoolURL: "stratum+tcp://qtc.kryptex.network:7049", Worker: "ncu-test",
		Wallet: Wallet{Primary: "prl1abc", Secondary: "B3RN", AccessToken: "eyJ.a.b"}}
	if err := ok.Validate(); err != nil {
		t.Fatalf("real-looking input rejected: %v", err)
	}
	if err := (RenderInput{}).Validate(); err != nil {
		t.Errorf("an empty sheet is a render concern, not a validation one: %v", err)
	}
	bad := map[string]func(*RenderInput){
		"newline":         func(in *RenderInput) { in.Worker = "a\nb" },
		"tab":             func(in *RenderInput) { in.Algo = "a\tb" },
		"nul":             func(in *RenderInput) { in.PoolURL = "a\x00b" },
		"space":           func(in *RenderInput) { in.PoolURL = "a b" },
		"nbsp":            func(in *RenderInput) { in.Wallet.Primary = "a\u00a0b" },
		"leading dash":    func(in *RenderInput) { in.Worker = "-x" },
		"double dash":     func(in *RenderInput) { in.Wallet.Secondary = "--help" },
		"long algo":       func(in *RenderInput) { in.Algo = strings.Repeat("a", maxAlgoLen+1) },
		"long pool":       func(in *RenderInput) { in.PoolURL = strings.Repeat("a", maxPoolLen+1) },
		"long worker":     func(in *RenderInput) { in.Worker = strings.Repeat("a", maxWorkerLen+1) },
		"long wallet":     func(in *RenderInput) { in.Wallet.Primary = strings.Repeat("a", maxWalletLen+1) },
		"long token":      func(in *RenderInput) { in.Wallet.AccessToken = strings.Repeat("a", maxTokenLen+1) },
		"invalid utf8":    func(in *RenderInput) { in.Worker = "a\xffb" },
		"token with ctrl": func(in *RenderInput) { in.Wallet.AccessToken = "a\x7fb" },
	}
	for name, mutate := range bad {
		in := ok
		mutate(&in)
		if err := in.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// the limits are inclusive
	edge := RenderInput{Worker: strings.Repeat("a", maxWorkerLen), Wallet: Wallet{AccessToken: strings.Repeat("a", maxTokenLen)}}
	if err := edge.Validate(); err != nil {
		t.Errorf("values at the limit rejected: %v", err)
	}
}
