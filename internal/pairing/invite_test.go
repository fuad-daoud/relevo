package pairing

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/refusal"
)

func TestAnInviteLivesTenMinutesAndFourWrongTries(t *testing.T) {
	v := NewInvite(start)
	if other := NewInvite(start); other.Code == v.Code || other.ID == v.ID || v.ID == "" || v.Code == (Code{}) {
		t.Fatal("two invites share an id or a code, or have none")
	}
	if !v.Valid(start) || !v.Valid(start.Add(10*time.Minute-1)) {
		t.Error("an invite is refused inside its ten minutes")
	}
	if v.Valid(start.Add(10 * time.Minute)) {
		t.Error("an invite is valid once its ten minutes are over")
	}
	for try := 1; try <= 5; try++ {
		var keep bool
		v, keep = v.afterWrongProof()
		if want := try < 5; keep != want || v.Valid(start) != want {
			t.Errorf("after %d wrong tries: kept %v, valid %v, want %v", try, keep, v.Valid(start), want)
		}
	}
}

func TestACodeReadsBackInEitherCase(t *testing.T) {
	code := NewInvite(start).Code
	text := code.Text()
	if len(text) != 26 {
		t.Errorf("a code is %d letters, want 26", len(text))
	}
	for _, s := range []string{text, strings.ToLower(text)} {
		if got, err := ParseCode(s); err != nil || got != code {
			t.Errorf("ParseCode gives another code back, err %v", err)
		}
	}
}

func TestCodesThatAreNotOneAreRefusedWithoutBeingRepeated(t *testing.T) {
	text := "AAAQEAYEAUDAOCAJBIFQYDIOB4"
	for name, s := range map[string]string{
		"empty": "", "short": text[:24], "long": text + "AA", "not base32": text[:25] + "1",
		"a line break": text[:13] + "\n" + text[13:], "set spare bits": text[:25] + "5", "padded": text + "======",
	} {
		_, err := ParseCode(s)
		if !errors.Is(err, refusal.ErrRefused) {
			t.Errorf("%s: err = %v, want a refusal", name, err)
		}
		if err != nil && strings.Contains(err.Error(), text[:12]) {
			t.Errorf("%s: the error repeats the code: %v", name, err)
		}
	}
}

func TestAPrintedInviteHidesItsCode(t *testing.T) {
	v := NewInvite(start)
	to := Invitation{Address: "zen:7433", Fingerprint: "sha256:x", Code: v.Code}
	var logged bytes.Buffer
	for _, h := range []slog.Handler{slog.NewJSONHandler(&logged, nil), slog.NewTextHandler(&logged, nil)} {
		slog.New(h).Info("made", "invite", v, "code", v.Code, "to", &to)
	}
	encoded, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	texts := []string{logged.String(), string(encoded)}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%x", "%d", "%q"} {
		texts = append(texts, fmt.Sprintf(verb, v), fmt.Sprintf(verb, v.Code), fmt.Sprintf(verb, &to))
	}
	for _, text := range texts {
		for _, secret := range spellings(v.Code[:]) {
			if strings.Contains(text, secret) {
				t.Errorf("the code is in %q", text)
			}
		}
	}
}

func TestAPrintedSelfHidesItsKey(t *testing.T) {
	self := machine(t, "zen")
	type holder struct{ Self Self }
	var logged bytes.Buffer
	for _, h := range []slog.Handler{slog.NewJSONHandler(&logged, nil), slog.NewTextHandler(&logged, nil)} {
		slog.New(h).Info("made", "self", self, "pointer", &self, "held", holder{self})
	}
	texts := []string{logged.String(), string(mustJSON(self)), string(mustJSON(holder{self}))}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%x", "%d", "%q"} {
		texts = append(texts, fmt.Sprintf(verb, self), fmt.Sprintf(verb, &self), fmt.Sprintf(verb, holder{self}))
	}
	for _, text := range texts {
		if !strings.Contains(text, "zen (01JZEN)") {
			t.Errorf("%q does not say which machine it is", text)
		}
		for _, secret := range keySpellings(self.Key) {
			if strings.Contains(text, secret) {
				t.Errorf("the private key is in %q", text)
			}
		}
	}
}

func TestTheJoinCommandReadsBack(t *testing.T) {
	fp := keys.Fingerprint([]byte("abc"))
	to := Invitation{Address: "192.168.1.5:7433", Fingerprint: fp, Code: NewInvite(start).Code}
	f := strings.Fields(to.Command())
	if len(f) != 6 || strings.Join(f[:3], " ") != "relevo machine join" {
		t.Fatalf("command has %d words, starting %v", len(f), f[:3])
	}
	// The fingerprint is compared and hashed as text, so it reads back in one case.
	got, err := ParseInvitation(f[3], "SHA256:"+strings.ToUpper(strings.TrimPrefix(f[4], "sha256:")), f[5])
	if err != nil || got != to {
		t.Errorf("read back %+v, %v, want %+v", got, err, to)
	}
	for _, address := range []string{
		"[::1]:7433", "[2001:db8::7]:7433", "zen.local:7433", "my_host-2:7433", "zen:1", "zen:65535", strings.Repeat("a", 253) + ":7433",
	} {
		if got, err := ParseInvitation(address, fp, f[5]); err != nil || got.Address != address {
			t.Errorf("address %s reads as %q, %v", address, got.Address, err)
		}
	}
}

func TestParseInvitationRefusesWithoutRepeatingAnArgument(t *testing.T) {
	fp, code := keys.Fingerprint([]byte("abc")), NewInvite(start).Code.Text()
	for _, args := range [][3]string{
		{"", fp, code}, {"zen", fp, code}, {":7433", fp, code}, {"zen:", fp, code}, {"zen:http", fp, code},
		{"me@zen:7433", fp, code}, {"zen:7433/x", fp, code}, {"zen:7433?", fp, code}, {"zen:7433#x", fp, code}, {"ze\nn:7433", fp, code},
		{"zen:0", fp, code}, {"zen:65536", fp, code}, {"zen:99999", fp, code}, {"zen:+7433", fp, code}, {"zen:07433", fp, code},
		{"fe80::1:7433", fp, code}, {"[fe80::1%eth0]:7433", fp, code}, {"[zen]:7433", fp, code}, {"[192.168.1.5]:7433", fp, code},
		{"$(x):7433", fp, code}, {"a;b:7433", fp, code}, {"-x:7433", fp, code}, {"zen\u202e:7433", fp, code}, {"ze\u00f1:7433", fp, code},
		{strings.Repeat("a", 254) + ":7433", fp, code}, {code + ":" + code, fp, code},
		{"zen:7433", "", code}, {"zen:7433", strings.TrimPrefix(fp, "sha256:"), code}, {"zen:7433", fp[:70], code}, {"zen:7433", fp[:70] + "z", code},
		{"zen:7433", fp, ""}, {"zen:7433", code, fp}, {code, fp, "zen:7433"}, {"zen:7433", code, code}, {code, fp, code},
	} {
		_, err := ParseInvitation(args[0], args[1], args[2])
		if !errors.Is(err, refusal.ErrRefused) {
			t.Errorf("ParseInvitation(%q) = %v, want a refusal", args, err)
			continue
		}
		if strings.Contains(err.Error(), code) {
			t.Errorf("the error repeats the code: %v", err)
		}
	}
}
