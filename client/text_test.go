package client

import "testing"

func TestClean(t *testing.T) {
	if got := Clean("a\x1b]0;x\x07b\u009bc\r\nd\u202ee\u2066f\u2028g\u200bh"); got != "a]0;xbcdefgh" {
		t.Errorf("%q", got)
	}
}

func TestDocumentID(t *testing.T) {
	for _, c := range []struct {
		body   string
		json   bool
		want   string
		errors bool
	}{
		{"id: m1\nhostname: x\n", false, "m1", false},
		{`{"id": "m2"}`, true, "m2", false},
		{`{"ID": "m3"}`, true, "m3", false},
		{"hostname: x\n", false, "", true},
		{"id: [\n", false, "", true},
	} {
		got, err := DocumentID([]byte(c.body), c.json)
		if got != c.want || (err != nil) != c.errors {
			t.Errorf("%q: %q %v", c.body, got, err)
		}
	}
}
