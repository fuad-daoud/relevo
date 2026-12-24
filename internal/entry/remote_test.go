package entry

import "testing"

func TestRemoteHasNoLoginAndNoDirectory(t *testing.T) {
	t.Parallel()
	for stored, want := range map[string]string{
		"":                                 "",
		"https://example.com/o/r":          "https://example.com/o/r",
		"http://example.com:8080/o/R%20x":  "http://example.com:8080/o/R%20x",
		"https://example.com/@scope/r":     "https://example.com/@scope/r",
		"https://oauth2:tok@example.com/r": "https://example.com/r",
		"https://tok@example.com":          "https://example.com",
		"https://a@b:tok@example.com/r":    "https://example.com/r",
		"https://example.com/r?token=tok":  "https://example.com/r",
		"https://example.com/r#tok":        "https://example.com/r",
		"ssh://me:tok@example.com:22/o/r":  "ssh://example.com:22/o/r",
		"me@example.com:o/r":               "example.com:o/r",
		"example.com:o/r":                  "example.com:o/r",
		// The login has a slash, so no parser can say where it ends.
		"https://me:to/k@example.com/r": "",
		"https:///o/r":                  "",
		"/home/me/r.git":                "",
		"/home/me/a:b.git":              "",
		"../r.git":                      "",
		"r":                             "",
		"file:///home/me/r.git":         "",
		"FILE://host/home/me/r.git":     "",
		"C:/Users/me/r.git":             "",
		`C:\Users\me\r.git`:             "",
		`\\host\share\me:r`:             "",
		"ext::ssh -i /home/me/key %S r": "",
		"ext::ssh://me@example.com/r":   "",
	} {
		if got := Remote(stored); got != want {
			t.Errorf("Remote(%q) = %q, want %q", stored, got, want)
		}
	}
}
