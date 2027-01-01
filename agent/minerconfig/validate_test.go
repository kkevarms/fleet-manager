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

func TestLoadDirRejectsEachKindOfHostileProfile(t *testing.T) {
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

func TestScriptsAndDeviceNamesAreNotMinerBinaries(t *testing.T) {
	for _, bin := range []string{"mine.bat", "run.CMD", "x.ps1", "x.lnk", "x.vbs", "x.js", "x.com", "x.scr", "x.pif", "x.wsf"} {
		if err := cliProfile("ok", bin).Validate(); err == nil {
			t.Errorf("script launcher %q accepted as a miner binary", bin)
		}
	}
	for _, name := range []string{"con", "CON", "nul", "aux", "prn", "com1", "COM9", "lpt1", "LPT9", "con.exe", "nul.json"} {
		if err := cliProfile("ok", name).Validate(); err == nil {
			t.Errorf("device name %q accepted as a binary", name)
		}
		if err := cliProfile(strings.ToLower(name), "miner").Validate(); err == nil && !strings.Contains(name, ".") {
			t.Errorf("device name %q accepted as a profile id", name)
		}
	}
	if ValidBareFileName("com") == false || ValidBareFileName("console") == false || ValidBareFileName("comb1") == false {
		t.Error("names that merely start like a device name must stay valid")
	}
}

func TestProfilesCannotMixModes(t *testing.T) {
	cases := map[string]MinerProfile{
		"config_file with a binary": {ID: "ok", DisplayName: "T", Invocation: "config_file", ConfigFile: "a.json", Binary: "../../../bin/sh",
			ConfigPatchTemplate: map[string]string{"a": "{{.Worker}}"}},
		"config_file with args": {ID: "ok", DisplayName: "T", Invocation: "config_file", ConfigFile: "a.json", ArgsTemplate: []string{"x"},
			ConfigPatchTemplate: map[string]string{"a": "{{.Worker}}"}},
		"cli_args with a config file": {ID: "ok", DisplayName: "T", Invocation: "cli_args", Binary: "m", ConfigFile: "/etc/passwd", ArgsTemplate: []string{"x"}},
		"cli_args with a patch": {ID: "ok", DisplayName: "T", Invocation: "cli_args", Binary: "m", ArgsTemplate: []string{"x"},
			ConfigPatchTemplate: map[string]string{"a": "b"}},
		"cli_args needing a token": {ID: "ok", DisplayName: "T", Invocation: "cli_args", Binary: "m", ArgsTemplate: []string{"x"}, RequiresAccessToken: true},
	}
	for name, p := range cases {
		if err := p.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A template can place values and make a piece of text conditional. It cannot
// loop, call functions or compute, so a profile cannot burn CPU or memory.
func TestTemplatesCanOnlyInsertFields(t *testing.T) {
	bad := []string{
		`{{range 300000000}}x{{end}}`,
		`{{printf "%99999999s" .Worker}}`,
		`{{.Worker | printf "%s"}}`,
		`{{template "x"}}`,
		`{{$x := .Worker}}{{$x}}`,
		`{{.Nonsense}}`,
		`{{.Wallet}}`,
		`{{with .Worker}}{{.}}{{end}}`,
		`{{len .Worker}}`,
		`{{index .Worker 0}}`,
		`{{if eq .Worker "x"}}y{{end}}`,
		`{{if .Worker}}{{printf "%d" 1}}{{end}}`,
		`{{.Worker`,
		strings.Repeat("a", maxTemplateLen+1),
	}
	for _, tmpl := range bad {
		if err := cliProfile("ok", "m").withArgs(tmpl).Validate(); err == nil {
			t.Errorf("template %q accepted", tmpl)
		}
	}
	for _, tmpl := range []string{
		`-w`, `{{.Wallet.Primary}}`, `{{.Wallet.Primary}}{{if .Wallet.Secondary}}@nock={{.Wallet.Secondary}}{{end}}`,
		`{{if .Worker}}--worker={{.Worker}}{{else}}--anon{{end}}`, `{{.Algo}}:{{.PoolURL}}`,
	} {
		if err := cliProfile("ok", "m").withArgs(tmpl).Validate(); err != nil {
			t.Errorf("template %q rejected: %v", tmpl, err)
		}
	}
}

func (p MinerProfile) withArgs(args ...string) MinerProfile {
	p.ArgsTemplate = args
	return p
}

func TestRequiredInputsComeFromUnconditionalFields(t *testing.T) {
	r := loadTestRegistry(t)
	want := map[string][]string{
		"wildrig-multi": {"algo", "pool_url", "worker", "wallet.primary"}, // secondary is inside {{if}}
		"onezero":       {"algo", "pool_url", "worker", "wallet.primary"},
		"jetski":        {"pool_url", "worker", "wallet.primary"},
		"qli":           {"pool_url", "worker", "wallet.primary", "wallet.access_token"},
	}
	for id, w := range want {
		p, _ := r.Get(id)
		if got := p.RequiredInputs(); strings.Join(got, ",") != strings.Join(w, ",") {
			t.Errorf("%s: RequiredInputs = %v, want %v", id, got, w)
		}
	}
	// a field used only inside {{if}} is optional
	p := cliProfile("ok", "m").withArgs(`{{if .Worker}}--worker={{.Worker}}{{end}}`, "-w", "{{.Wallet.Primary}}")
	if got := p.RequiredInputs(); strings.Join(got, ",") != "wallet.primary" {
		t.Errorf("optional worker became required: %v", got)
	}
}

func TestRenderNamesTheMissingInput(t *testing.T) {
	r := loadTestRegistry(t)
	p, _ := r.Get("wildrig-multi")
	_, err := p.Render(RenderInput{Algo: "pearlhash", PoolURL: "p:1", Worker: "w"})
	if err == nil || !strings.Contains(err.Error(), "wallet.primary") {
		t.Errorf("want an error naming wallet.primary, got %v", err)
	}
	if _, err := p.Render(RenderInput{Algo: "pearlhash", PoolURL: "p:1", Worker: "w", Wallet: Wallet{Primary: "x"}}); err != nil {
		t.Errorf("secondary wallet is optional: %v", err)
	}
}

func TestLoadDirKeepsGoodProfilesAndNamesTheBadOnes(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("a-good.json", `{"id":"mine","display_name":"Mine","invocation":"cli_args","binary":"mine","args_template":["-w","{{.Wallet.Primary}}"]}`)
	write("b-bad.json", `{"id":"../x","display_name":"X","invocation":"cli_args","binary":"x","args_template":["a"]}`)
	write("c-good.json", `{"id":"mine2","display_name":"Mine 2","invocation":"cli_args","binary":"mine2","args_template":["-w","{{.Wallet.Primary}}"]}`)
	write("d-bad.json", `not json`)

	r, _ := NewRegistry()
	err := r.LoadDir(dir)
	if err == nil {
		t.Fatal("bad profiles should be reported")
	}
	for _, name := range []string{"b-bad.json", "d-bad.json"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error does not name %s: %v", name, err)
		}
	}
	for _, id := range []string{"mine", "mine2"} {
		if _, ok := r.Get(id); !ok {
			t.Errorf("good profile %s was dropped because of the bad ones", id)
		}
	}
	if _, ok := r.Get("../x"); ok {
		t.Error("the hostile profile was loaded")
	}
}

func TestUsedInputsListsEveryFieldTheTemplatesMention(t *testing.T) {
	p := MinerProfile{ID: "t", DisplayName: "T", Invocation: "cli_args", Binary: "t",
		ArgsTemplate: []string{"-w", "{{.Wallet.Primary}}", "{{if .Wallet.Secondary}}", "--w2", "{{.Wallet.Secondary}}", "{{end}}", "{{if .Worker}}{{.Algo}}{{end}}"}}
	got := p.UsedInputs()
	for _, want := range []string{"wallet.primary", "wallet.secondary", "worker", "algo"} {
		if !got[want] {
			t.Errorf("%s is used by the templates but not listed: %v", want, got)
		}
	}
	for _, not := range []string{"wallet.access_token", "pool_url"} {
		if got[not] {
			t.Errorf("%s is not used by the templates but was listed: %v", not, got)
		}
	}
	cfg := MinerProfile{ID: "c", DisplayName: "C", Invocation: "config_file", ConfigFile: "c.json",
		ConfigPatchTemplate: map[string]string{"a.b": "{{.Wallet.AccessToken}}"}}
	if got := cfg.UsedInputs(); !got["wallet.access_token"] || len(got) != 1 {
		t.Errorf("config patch templates: %v", got)
	}
	var none MinerProfile
	if got := none.UsedInputs(); len(got) != 0 {
		t.Errorf("a profile without templates uses nothing: %v", got)
	}
}
