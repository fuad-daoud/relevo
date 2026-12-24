package sanitize

import (
	"strings"
	"testing"
)

// TestSecrets pins each secret shape and the long strings that are not one. The
// token-shaped values are split: a contiguous one trips repository secret scanning.
func TestSecrets(t *testing.T) {
	t.Parallel()
	const commit = "857a8fa2b7d0d1b6b7b5e40c5f2a0de3f4c7a1b9"
	for in, want := range map[string]string{
		"key sk-ant-" + "api03-AbCdEfGhIjKlMnOp refused":                           "key " + Redacted + " refused",
		"sk-proj-" + "AbCdEfGhIjKlMnOpQrStUvWx":                                    Redacted,
		"ghp_" + "16C7e42F292c6912E7710c838347Ae178B4a":                            Redacted,
		"github_pat_" + "11ABCDEFG0abcdefghijkl_ABCDEFGHIJ":                        Redacted,
		"AKIAIOSFODNN7EXAMPLE":                                                     Redacted,
		"xox" + "b-123456789012-abcdefghijklmnop":                                  Redacted,
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgN":                  Redacted,
		"a -----BEGIN RSA PRIVATE KEY-----\nMIIE\n-----END RSA PRIVATE KEY----- b": "a " + Redacted + " b",
		"Authorization: Bearer abcdefgh12345678":                                   "Authorization: " + Redacted,
		"url?token=abc123&other=1":                                                 "url?" + Redacted + "&other=1",
		"QWxhZGRpbjpvcGVuIHNlc2FtZQ0YzAbCdEfGhIjKlMnOpQrSt==":                      Redacted,
		"commit " + commit:                                                         "commit " + commit,
		strings.ToUpper(commit):                                                    strings.ToUpper(commit),
		"QWxhZGRpbjpvcGVuIHNlc2FtZQ0YzAbCdEfGhIjK":                                 Redacted,
		strings.Repeat("a", 64):                                                    strings.Repeat("a", 64),
		"429 resets in 51m30s":                                                     "429 resets in 51m30s",
		commit + commit[:8] + "AB":                                                 Redacted,
	} {
		checkSecrets(t, in, want)
	}
}

// checkSecrets also pins that a second pass changes nothing: a reason is cleaned by the
// machine that sends it and again by the one that stores it, and then compared.
func checkSecrets(t *testing.T, in, want string) {
	t.Helper()
	got := Secrets(in)
	if got != want {
		t.Errorf("Secrets(%q) = %q, want %q", in, got, want)
	}
	if again := Secrets(got); again != got {
		t.Errorf("Secrets(%q) = %q, want it unchanged", got, again)
	}
}

// TestSecretsWithAName pins the spellings in which a value is secret by what names it.
func TestSecretsWithAName(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"429 for api_key=abc123secret now":                  "429 for api_key=" + Redacted + " now",
		"429 access_token=abc123secret":                     "429 access_token=" + Redacted,
		"refresh_token=abc123secret&x=1":                    "refresh_token=" + Redacted + "&x=1",
		"OPENAI_API_KEY=abc123":                             "OPENAI_API_KEY=" + Redacted,
		"429 x-api-key: abc123secret":                       "429 x-api-key: " + Redacted,
		"X-Api-Key:abc123secret, retry":                     "X-Api-Key:" + Redacted + ", retry",
		`{"apiKey":"abc123secret","code":429}`:              `{"apiKey":` + Redacted + `,"code":429}`,
		`{"githubToken" : "two words"}`:                     `{"githubToken" : ` + Redacted + `}`,
		`{\"client_secret\":\"abc123secret\",\"code\":429}`: `{\"client_secret\":` + Redacted + `,\"code\":429}`,
		`{"password":"ab\"cd","code":429}`:                  `{"password":` + Redacted + `,"code":429}`,
		`{"apiKey":"abc123sec`:                              `{"apiKey":` + Redacted,
		"password = 'two words' refused":                    "password = " + Redacted + " refused",
		"Invalid API key: abc123secret":                     "Invalid API key: " + Redacted,
		"Authorization: Basic dXNlcjpwYXNz refused":         "Authorization: " + Redacted + " refused",
		`"Authorization":"Basic dXNlcjpwYXNz"`:              `"Authorization":"` + Redacted + `"`,
		"Proxy-Authorization: abc123secret":                 "Proxy-Authorization: " + Redacted,
		"GET https://u:pass@host/v1?x=1":                    "GET https://" + Redacted + "@host/v1?x=1",
		"redis://:pass@host:6379":                           "redis://" + Redacted + "@host:6379",
		"{Authorization: Basic dXNlcjpwYXNz,}":              "{Authorization: " + Redacted + ",}",
		"ya29." + "a0AfH6SMBxyz-12":                         Redacted,
		"gsk_" + "AbCdEfGhIjKlMnOpQrSt":                     Redacted,
		"AIza" + "SyA1234567890abcdefghijklmnopqrstuv":      Redacted,
		"ghu_" + "16C7e42F292c6912E7710c838347Ae178B4a":     Redacted,
		"429 --api-key abc123secret now":                    "429 --api-key " + Redacted + " now",
		"-token 'two words' --model m":                      "-token " + Redacted + " --model m",
		"Incorrect API key provided: abc123secret":          "Incorrect API key provided: " + Redacted,
		"429 Cookie: session=abc123secret refused":          "429 Cookie: " + Redacted + " refused",
		"Cookie: a=1; token=abc123; b=2; c=\"x y\" refused": "Cookie: " + Redacted + " refused",
		"Cookie: token=abc123; sid=abc123secret":            "Cookie: " + Redacted,
		"Set-Cookie: sid=abc123secret; Secure":              "Set-Cookie: " + Redacted + "; Secure",
		`{"cookie":"a=1; sid=abc123","code":429}`:           `{"cookie":` + Redacted + `,"code":429}`,
		"passwd=hunter2":                                    Redacted,
		`{"dbPasswd":"hunter2"}`:                            `{"dbPasswd":` + Redacted + `}`,
		"password=ab}cd refused":                            Redacted + " refused",
		`{"key":1}`:                                         `{"key":` + Redacted + `}`,
		`[{\"key\":1}]`:                                     `[{\"key\":` + Redacted + `}]`,
		`{"X-Api-Key":["abc123","def456"],"code":429}`:      `{"X-Api-Key":` + Redacted + `,"code":429}`,
		`{"authorization":["Basic dXNlcjpwYXNz"]}`:          `{"authorization":` + Redacted + `}`,
		`{"authorization":["abc123secret"]}`:                `{"authorization":` + Redacted + `}`,
		`{"cookie":["session=abc123secret"]}`:               `{"cookie":` + Redacted + `}`,
		`{\"cookie\":[\"a=1; sid=abc123\"],\"code\":429}`:   `{\"cookie\":` + Redacted + `,\"code\":429}`,
		`{"Proxy-Authorization":["Bearer abc12345","b c"]}`: `{"Proxy-Authorization":` + Redacted + `}`,
		"map[Authorization:[Basic dXNlcjpwYXNz] Via:[x]]":   "map[Authorization:" + Redacted + " Via:[x]]",
		"map[Set-Cookie:[a=1; Secure sid=abc123] Via:[x]]":  "map[Set-Cookie:" + Redacted + " Via:[x]]",
		"map[X-Api-Key:[abc123 def456] Via:[x]]":            "map[X-Api-Key:" + Redacted + " Via:[x]]",
		`X-Api-Key: ["abc123", "def456"]`:                   "X-Api-Key: " + Redacted,
		"X-Api-Key: [abc]123 refused":                       "X-Api-Key: " + Redacted + " refused",
		`{"cookie":"sid=abc123"}`:                           `{"cookie":` + Redacted + `}`,
		"Cookie: sk-ant-" + "abcdefgh.abc123=1 refused":     "Cookie: " + Redacted + " refused",
		"hf_" + "AbCdEfGhIjKlMnOpQrSt":                      Redacted,
		"sk_" + "live_AbCdEfGhIjKlMnOpQrSt":                 Redacted,
		"rk_" + "test_AbCdEfGhIjKlMnOpQrSt":                 Redacted,
		"ghr_" + "16C7e42F292c6912E7710c838347Ae178B4a":     Redacted,
	} {
		checkSecrets(t, in, want)
	}
}

// TestSecretsKeepsWhatALimitSays pins lines that name a key, a token or a host and hold
// no secret.
func TestSecretsKeepsWhatALimitSays(t *testing.T) {
	t.Parallel()
	for _, s := range []string{
		"This request requires more credits, or fewer max_tokens. You requested up to 131072 tokens, but can only afford 34217.",
		"tokens: 5000 of 4000 used, resets at 23:30",
		`{"input_tokens":15123,"max_tokens":100}`,
		"monkey: banana",
		"Basic subscription quota exhausted",
		"Invalid API key provided",
		"run with --max-tokens 4096, or --api-key --model m",
		"schf_aaaaaaaaaaaaaaaaaaaa and task_live_aaaaaaaaaaaaaaaaaaaa",
		"cookies: 3",
		"https://host:8443/v1/a:b@c and ssh://git@host/x",
		`{"url":"https://host:8443","by":"a@b"}`,
	} {
		checkSecrets(t, s, s)
	}
}
