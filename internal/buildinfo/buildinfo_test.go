package buildinfo

import "testing"

func TestIsRelease(t *testing.T) {
	good := []string{"v0.1.0", "v1.22.333", "v2.0.0-rc.1", "v1.0.0-beta-2"}
	bad := []string{"", "dev", "0.1.0", "v1", "v1.2", "v1.2.3.4", "v1.2.3-", "v1.2.3 ", "v1.2.3/../x", "v1.2.3;rm", "v1.2.3\n", "v1.2.3-$(x)", "V1.2.3",
		"v1.2.3-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	for _, v := range good {
		if !IsRelease(v) {
			t.Errorf("%q should be a release", v)
		}
	}
	for _, v := range bad {
		if IsRelease(v) {
			t.Errorf("%q should not be a release", v)
		}
	}
}
