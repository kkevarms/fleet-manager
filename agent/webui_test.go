package main

import (
	"io/fs"
	"regexp"
	"testing"
)

// The page is served with a CSP that forbids inline script and style. These
// checks keep it that way, and keep untrusted text (GPU names, miner names)
// from ever being parsed as HTML.
func TestUIWorksUnderTheContentSecurityPolicy(t *testing.T) {
	read := func(name string) string {
		b, err := fs.ReadFile(webUI, "web/"+name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	html, js := read("index.html"), read("app.js")

	for _, tag := range regexp.MustCompile(`(?is)<script[^>]*>`).FindAllString(html, -1) {
		if !regexp.MustCompile(`(?i)\ssrc\s*=`).MatchString(tag) {
			t.Errorf("inline <script> in index.html: %s", tag)
		}
	}
	if m := regexp.MustCompile(`(?i)\son[a-z]+\s*=`).FindString(html); m != "" {
		t.Errorf("inline event handler in index.html: %q", m)
	}
	if m := regexp.MustCompile(`(?is)<style|\sstyle\s*=`).FindString(html); m != "" {
		t.Errorf("inline style in index.html: %q", m)
	}
	for _, banned := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "new Function"} {
		if regexp.MustCompile(regexp.QuoteMeta(banned)).MatchString(js) {
			t.Errorf("app.js uses %s", banned)
		}
	}
}
