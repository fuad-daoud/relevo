package sanitize

import (
	"regexp"
	"strings"
)

// secretRe are the secret shapes, in the order they must run: a shape that
// is a special case of a later one comes first.
var secretRe = []*regexp.Regexp{
	regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]{8,}`),
	regexp.MustCompile(`sk-[A-Za-z0-9_-]{20,}`),
	regexp.MustCompile(`(?:gh[oprsu]_|github_pat_|gsk_)[A-Za-z0-9_]{16,}`),
	regexp.MustCompile(`\bhf_[A-Za-z0-9]{16,}`),
	regexp.MustCompile(`\b[rs]k_(?:live|test)_[A-Za-z0-9]{16,}`),
	regexp.MustCompile(`AIza[A-Za-z0-9_-]{30,}`),
	regexp.MustCompile(`ya29\.[A-Za-z0-9._-]{8,}`),
	regexp.MustCompile(`AKIA[A-Z0-9]{12,}`),
	regexp.MustCompile(`xox[baprs]-[A-Za-z0-9-]{10,}`),
	regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}(?:\.[A-Za-z0-9_-]+)+`),
	regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----`),
	regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._~+/=-]{8,}`),
	regexp.MustCompile(`(?i)\b` + secretWord + `=[^\s&,;"']+`),
}

// namedRe are the shapes in which the text before a value is what says it is secret.
// That text stays, so a reader still sees what was refused. A value that is already
// redacted matches again and gives the same text, so cleaning twice changes nothing.
var namedRe = []struct {
	re   *regexp.Regexp
	with string
}{
	// First, because a pattern below would take one pair of the header and leave the rest.
	{regexp.MustCompile(`(?i)(\b(?:[\w-]*[_-])?cookie` + separator + `)(?:` + list + `|` + cookies + `|` + quoted + `)`), "${1}" + Redacted},
	// Only after the name of the header: "Basic" alone is also a subscription.
	{regexp.MustCompile(`(?i)(authorization` + separator + `\\*["']?)(?:` + Redacted + `|` + list + `|(?:[a-z][a-z0-9-]*[ \t]+)?[^\s,;"'\\]+)`), "${1}" + Redacted},
	// The name must begin with a word, or a word that only ends like one would count.
	{regexp.MustCompile(`(\b` + secretName + `(?:[ \t]+provided)?` + assign + `)(?:` + quoted + `|` + list + `|[^\s&,;"']+)`), "${1}" + Redacted},
	// In JSON a bracket ends a value that has no quotes.
	{regexp.MustCompile(`(\b` + secretName + `\\*["']` + assign + `)(?:` + quoted + `|` + list + `|[^\s&,;"'}\]]+)`), "${1}" + Redacted},
	// A word that begins with a dash is the next flag and no value.
	{regexp.MustCompile(`((?:^|[^\w-])--?` + secretName + `[ \t]+)(?:` + quoted + `|[^\s&,;"'-][^\s&,;"']*)`), "${1}" + Redacted},
	// The user goes too, because some services take the token in its place.
	{regexp.MustCompile(`(://)[^\s/?#"]*:[^\s/?#"]*@`), "${1}" + Redacted + "@"},
}

const (
	// separator is what stands between a name and its value in a header, an
	// assignment and JSON, also in JSON that is itself inside a JSON string.
	separator = `\\*["']?` + assign
	assign    = `[ \t]*[:=][ \t]*`
	// quoted is a value in quotes, or one already redacted. The closing quote may be
	// missing, because a text can be cut.
	quoted = Redacted + `|\\+"[^"\n]*"?|"(?:\\.|[^"\\\n])*"?|'[^'\n]*'?`
	// list is the values of a header in JSON or in a printed Go map, with any text right
	// behind it: a value can begin with a bracket and be no list.
	list = `\[[^\]\n]*\]?[^\s&,;"'}\]]*`
	// cookies is every pair of a cookie header, also where a pair is already redacted. The
	// bracket that closes the JSON around a redacted one is not part of it.
	cookies = `(?:` + Redacted + `[^\s;,"'\\=}\]]*|[^\s;,"'\\=]+)(?:=` + cookieValue + `)?(?:;[ \t]*(?:` + Redacted + `|[^\s;,"'\\=]+=` + cookieValue + `))*`
	// A cookie may have quotes around its value.
	cookieValue = `(?:"[^"\n]*"?|[^\s;,"'\\]*)`

	secretWord = `(?:key|token|secret|passw(?:or)?d)`
	secretName = `(?:(?i:(?:[\w-]*[_-])?(?:api|access|auth|client|refresh)?` + secretWord + `)` +
		`|[A-Za-z0-9]+(?:Key|Token|Secret|Passw(?:or)?d))`
)

// runRe matches a run long enough to be a base64 or base62 secret. A run never
// spans a path separator, so a long path segment is not mistaken for a token.
var runRe = regexp.MustCompile(`[A-Za-z0-9+]{40,}={0,2}`)

// Secrets replaces every secret-shaped string. A long run is only a secret when it
// cannot be a commit id: hex of 40 characters or fewer is kept, so that a text can
// still name a commit.
func Secrets(s string) string {
	for _, re := range secretRe {
		s = re.ReplaceAllString(s, Redacted)
	}
	for _, n := range namedRe {
		s = n.re.ReplaceAllString(s, n.with)
	}
	return runRe.ReplaceAllStringFunc(s, func(m string) string {
		core := strings.TrimRight(m, "=")
		if len(core) <= 40 && isHex(core) {
			return m
		}
		if !mixesCaseAndDigits(core) {
			return m
		}
		return Redacted
	})
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return len(s) > 0
}

// mixesCaseAndDigits reports whether s carries an upper-case letter, a
// lower-case letter and a digit -- the mix a base64 secret has and a word, a
// path or a hexadecimal id does not.
func mixesCaseAndDigits(s string) bool {
	var upper, lower, digit bool
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z':
			upper = true
		case c >= 'a' && c <= 'z':
			lower = true
		case c >= '0' && c <= '9':
			digit = true
		}
	}
	return upper && lower && digit
}
