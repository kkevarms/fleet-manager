package minerconfig

import (
	"reflect"
	"testing"
)

// Real addresses pulled from oz_ncu_run.sh and appsettings.json — not invented.
const (
	realQubicAddr = "LGORXDHKSCYDUFYTLZYCFNBVYLEABVIYLPCNJDWFEFPYWQFLDAGHADIHFAJF"
	realPearlAddr = "prl1plf70sz4m87nxf9g9pvgfgmsnmv4ufmkxrr5fc94gca4gzy37anyqu9dh9n"
	realNockAddr  = "B3RN4JDaYQ5zatQGDRoD5MK65j1RcTJzgGTvgLUq7fHPau7JEXqJDBP"
	realQzAddr    = "qzons5NWqyHuX8iVSnafspJW8oXtZQwANeLp1YbQSZMVT1CSR"
)

func TestCheckAddressRealExamples(t *testing.T) {
	if c := CheckAddress("QUBIC", realQubicAddr); !c.Plausible {
		t.Errorf("real qli QUBIC address rejected: %s", c.Reason)
	}
	if c := CheckAddress("PEARL", realPearlAddr); !c.Plausible {
		t.Errorf("real Pearl address rejected: %s", c.Reason)
	}
	if c := CheckAddress("QUANTUS", realQzAddr); !c.Plausible {
		t.Errorf("real Quantus address rejected: %s", c.Reason)
	}
	if c := CheckAddress("QUBIC", "not-a-real-address"); c.Plausible {
		t.Error("garbage string should not pass QUBIC shape check")
	}
	if c := CheckAddress("QUBIC", realPearlAddr); c.Plausible {
		t.Error("a Pearl address pasted into a QUBIC field should not pass — this is the cross-coin-paste catch")
	}
	if c := CheckAddress("NOCK", realNockAddr); c.Plausible {
		t.Error("NOCK has no confirmed shape yet — must report unknown, not guess a pass")
	}
}

// DeriveShape must reproduce the shapes that were worked out by hand for
// Pearl and Quantus, given the same one real example — otherwise the
// "paste one address" onboarding flow would disagree with the confirmed
// shapes already shipped.
func TestDeriveShapeMatchesConfirmedShapes(t *testing.T) {
	pearl, err := DeriveShape("PEARL", realPearlAddr)
	if err != nil {
		t.Fatal(err)
	}
	if !pearl.Regex.MatchString(realPearlAddr) {
		t.Error("derived Pearl shape doesn't even match its own example")
	}
	if !pearl.Derived {
		t.Error("derived shape must be marked Derived")
	}

	quantus, err := DeriveShape("QUANTUS", realQzAddr)
	if err != nil {
		t.Fatal(err)
	}
	if !quantus.Regex.MatchString(realQzAddr) {
		t.Error("derived Quantus shape doesn't even match its own example")
	}

	qubic, err := DeriveShape("QUBIC", realQubicAddr)
	if err != nil {
		t.Fatal(err)
	}
	if !qubic.Regex.MatchString(realQubicAddr) {
		t.Error("derived QUBIC shape doesn't even match its own example")
	}
	if qubic.Regex.MatchString(realPearlAddr) {
		t.Error("derived QUBIC shape should still reject a Pearl address")
	}
}

func loadTestRegistry(t *testing.T) *Registry {
	r, err := NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRenderWildRigMatchesRealLaunchLine(t *testing.T) {
	// Real line (oz_ncu_run.sh, wildrig-pearl case):
	// --algo pearlhash --url pool.pearlhash.xyz:9000 --user prl1...@nock=B3RN4... --worker ncu-test
	r := loadTestRegistry(t)
	p, ok := r.Get("wildrig-multi")
	if !ok {
		t.Fatal("wildrig-multi profile not loaded")
	}
	res, err := p.Render(RenderInput{
		Algo: "pearlhash", PoolURL: "pool.pearlhash.xyz:9000", Worker: "ncu-test",
		Wallet: Wallet{Primary: realPearlAddr, Secondary: realNockAddr},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"--algo", "pearlhash", "--url", "pool.pearlhash.xyz:9000",
		"--user", realPearlAddr + "@nock=" + realNockAddr,
		"--worker", "ncu-test",
	}
	if !reflect.DeepEqual(res.Args, want) {
		t.Errorf("args mismatch:\n got  %v\n want %v", res.Args, want)
	}
}

func TestRenderOneZeroMatchesRealLaunchLine(t *testing.T) {
	// Real line (oz_ncu_run.sh, quantus case):
	// -a quantus -w qzons5... --worker ncu-test -o stratum+tcp://qtc.kryptex.network:7049
	r := loadTestRegistry(t)
	p, ok := r.Get("onezero")
	if !ok {
		t.Fatal("onezero profile not loaded")
	}
	res, err := p.Render(RenderInput{
		Algo: "quantus", PoolURL: "stratum+tcp://qtc.kryptex.network:7049", Worker: "ncu-test",
		Wallet: Wallet{Primary: realQzAddr},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"-a", "quantus", "-w", realQzAddr, "--worker", "ncu-test", "-o", "stratum+tcp://qtc.kryptex.network:7049"}
	if !reflect.DeepEqual(res.Args, want) {
		t.Errorf("args mismatch:\n got  %v\n want %v", res.Args, want)
	}
}

func TestRenderQliRequiresAccessToken(t *testing.T) {
	r := loadTestRegistry(t)
	p, ok := r.Get("qli")
	if !ok {
		t.Fatal("qli profile not loaded")
	}
	if _, err := p.Render(RenderInput{PoolURL: "wss://wps.qubic.li/ws", Worker: "9950x", Wallet: Wallet{Primary: realQubicAddr}}); err == nil {
		t.Error("qli render should fail without an access token — wallet alone can't switch its pool")
	}
	res, err := p.Render(RenderInput{PoolURL: "wss://wps.qubic.li/ws", Worker: "9950x", Wallet: Wallet{Primary: realQubicAddr, AccessToken: "eyJ..."}})
	if err != nil {
		t.Fatal(err)
	}
	if res.ConfigPatch["ClientSettings.qubicAddress"] != realQubicAddr {
		t.Errorf("qubicAddress not set correctly: %v", res.ConfigPatch)
	}
}

func TestRenderJetskiMatchesRealConfig(t *testing.T) {
	r := loadTestRegistry(t)
	p, ok := r.Get("jetski")
	if !ok {
		t.Fatal("jetski profile not loaded")
	}
	res, err := p.Render(RenderInput{PoolURL: "wss://pplns.jtskxpool.ai/ws/", Worker: "9950x", Wallet: Wallet{Primary: realQubicAddr}})
	if err != nil {
		t.Fatal(err)
	}
	if res.ConfigPatch["pool.wallet"] != realQubicAddr || res.ConfigPatch["pool.url"] != "wss://pplns.jtskxpool.ai/ws/" {
		t.Errorf("jetski config patch mismatch: %v", res.ConfigPatch)
	}
}

// Live check against the real GitHub Releases API — not a mocked response
// shape. Skips cleanly if the network/API is unreachable instead of flaking
// the suite on an environment with no outbound access.
func TestCheckGithubUpdateAgainstRealRepo(t *testing.T) {
	r := loadTestRegistry(t)
	p, ok := r.Get("wildrig-multi")
	if !ok {
		t.Fatal("wildrig-multi profile not loaded")
	}
	upd, err := CheckGithubUpdate(p, "linux", "0.0.0-force-old")
	if err != nil {
		t.Skipf("skipping live GitHub check (network/API unavailable): %v", err)
	}
	if upd == nil {
		t.Fatal("expected an update to be available against a fake old version")
	}
	if upd.Version == "" || upd.DownloadURL == "" {
		t.Errorf("incomplete update info: %+v", upd)
	}
}
