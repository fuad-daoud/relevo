package db

import (
	"errors"
	"testing"
	"time"
)

func consentNow() time.Time { return time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC) }

// TestRepoConsentUnsetReadsUnset pins the default: a repo relevo has never
// seen, or a ref naming no key, answers unset and never errors.
func TestRepoConsentUnsetReadsUnset(t *testing.T) {
	d := openTestDB(t)
	for _, ref := range []Repo{
		{OriginURL: ptr("https://github.com/o/r"), CommonDir: ptr("/repo/.git")},
		{},
		{OriginURL: ptr("")},
	} {
		c, err := d.RepoConsent(ref)
		if err != nil {
			t.Fatalf("RepoConsent(%+v): %v", ref, err)
		}
		if c != ConsentUnset {
			t.Errorf("RepoConsent(%+v) = %q, want unset", ref, c)
		}
	}
}

// TestRepoConsentRoundTrip pins the keys: an answer written through a ref with
// both keys reads back through either, a common-dir-only repo works, and the
// last answer wins.
func TestRepoConsentRoundTrip(t *testing.T) {
	d := openTestDB(t)
	now := consentNow()

	if _, err := d.SetRepoConsent(Repo{OriginURL: ptr("https://github.com/o/r"), CommonDir: ptr("/repo/.git")}, ConsentYes, now); err != nil {
		t.Fatalf("SetRepoConsent yes: %v", err)
	}
	for _, ref := range []Repo{
		{OriginURL: ptr("https://github.com/o/r")},
		{CommonDir: ptr("/repo/.git")},
	} {
		c, err := d.RepoConsent(ref)
		if err != nil {
			t.Fatalf("RepoConsent(%+v): %v", ref, err)
		}
		if c != ConsentYes {
			t.Errorf("RepoConsent(%+v) = %q, want yes", ref, c)
		}
	}

	if _, err := d.SetRepoConsent(Repo{CommonDir: ptr("/other/.git")}, ConsentNo, now); err != nil {
		t.Fatalf("SetRepoConsent no: %v", err)
	}
	if _, err := d.SetRepoConsent(Repo{CommonDir: ptr("/other/.git")}, ConsentYes, now.Add(time.Hour)); err != nil {
		t.Fatalf("SetRepoConsent overwrite: %v", err)
	}
	// A ref with an unknown origin but the known common dir falls back to the
	// second key and still finds the row.
	c, err := d.RepoConsent(Repo{OriginURL: ptr("https://github.com/o/else"), CommonDir: ptr("/other/.git")})
	if err != nil {
		t.Fatalf("RepoConsent fallback: %v", err)
	}
	if c != ConsentYes {
		t.Errorf("RepoConsent fallback = %q, want yes", c)
	}

	// An ingest upsert fills a missing column and must not clear the answer.
	if _, err := d.UpsertRepo(Repo{OriginURL: ptr("https://github.com/o/r"), CommonDir: ptr("/repo/.git"), FirstSeen: now}); err != nil {
		t.Fatalf("UpsertRepo: %v", err)
	}
	c, err = d.RepoConsent(Repo{OriginURL: ptr("https://github.com/o/r")})
	if err != nil {
		t.Fatalf("RepoConsent after upsert: %v", err)
	}
	if c != ConsentYes {
		t.Errorf("consent after upsert = %q, want yes", c)
	}
}

// TestSetRepoConsentClearsUnset pins that unset is storable: reset returns a
// repo to the ask state, and a refused value writes nothing.
func TestSetRepoConsentClearsUnset(t *testing.T) {
	d := openTestDB(t)
	ref := Repo{CommonDir: ptr("/repo/.git")}

	if _, err := d.SetRepoConsent(ref, ConsentYes, consentNow()); err != nil {
		t.Fatalf("SetRepoConsent yes: %v", err)
	}
	if _, err := d.SetRepoConsent(ref, ConsentUnset, consentNow()); err != nil {
		t.Fatalf("SetRepoConsent unset: %v", err)
	}
	c, err := d.RepoConsent(ref)
	if err != nil {
		t.Fatalf("RepoConsent: %v", err)
	}
	if c != ConsentUnset {
		t.Errorf("consent after reset = %q, want unset", c)
	}

	_, err = d.SetRepoConsent(ref, Consent("maybe"), consentNow())
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("SetRepoConsent(maybe) error = %v, want ErrInvalid", err)
	}
	c, err = d.RepoConsent(ref)
	if err != nil {
		t.Fatalf("RepoConsent: %v", err)
	}
	if c != ConsentUnset {
		t.Errorf("consent after refused write = %q, want unset", c)
	}
}

// TestSessionConsentRoundTrip pins the session answer and told writes on an
// upgraded file: the answer overwrites, told round-trips, and an invalid value
// is refused, and so is a session without a kind or an id.
func TestSessionConsentRoundTrip(t *testing.T) {
	d := openTestDB(t)

	if err := d.SetSessionConsent("claude", "s1", ConsentNo, consentNow()); err != nil {
		t.Fatalf("SetSessionConsent no: %v", err)
	}
	if c, err := d.SessionConsent("claude", "s1"); err != nil || c != ConsentNo {
		t.Errorf("SessionConsent = (%q, %v), want no", c, err)
	}
	if err := d.SetSessionConsent("claude", "s1", ConsentYes, consentNow()); err != nil {
		t.Fatalf("SetSessionConsent yes: %v", err)
	}
	if c, err := d.SessionConsent("claude", "s1"); err != nil || c != ConsentYes {
		t.Errorf("SessionConsent after overwrite = (%q, %v), want yes", c, err)
	}

	if err := d.SetSessionTold("claude", "s1", "mastermind:mm_aaaaaaaaaaaa:architect-1", consentNow()); err != nil {
		t.Fatalf("SetSessionTold: %v", err)
	}
	told, ok, err := d.SessionTold("claude", "s1")
	if err != nil || !ok || told != "mastermind:mm_aaaaaaaaaaaa:architect-1" {
		t.Errorf("SessionTold = (%q, %v, %v), want the stored token", told, ok, err)
	}
	// The two columns are independent: the answer survives a told write and the
	// other way round.
	if err := d.SetSessionConsent("claude", "s1", ConsentUnset, consentNow()); err != nil {
		t.Fatalf("SetSessionConsent unset: %v", err)
	}
	if c, err := d.SessionConsent("claude", "s1"); err != nil || c != ConsentUnset {
		t.Errorf("SessionConsent after unset = (%q, %v), want unset", c, err)
	}
	if told, ok, err := d.SessionTold("claude", "s1"); err != nil || !ok || told != "mastermind:mm_aaaaaaaaaaaa:architect-1" {
		t.Errorf("SessionTold after an answer clear = (%q, %v, %v), want it kept", told, ok, err)
	}

	if err := d.SetSessionConsent("claude", "s1", Consent("maybe"), consentNow()); !errors.Is(err, ErrInvalid) {
		t.Fatalf("SetSessionConsent(maybe) error = %v, want ErrInvalid", err)
	}
	for _, s := range []struct{ kind, id string }{{"", "s1"}, {"claude", ""}} {
		if err := d.SetSessionConsent(s.kind, s.id, ConsentYes, consentNow()); !errors.Is(err, ErrInvalid) {
			t.Errorf("SetSessionConsent(%q, %q) error = %v, want ErrInvalid", s.kind, s.id, err)
		}
	}
}

// TestClearSessionConsent pins reset's write: the session's own answer and its
// told baseline go together, without disturbing another session.
func TestClearSessionConsent(t *testing.T) {
	d := openTestDB(t)

	if err := d.SetSessionConsent("claude", "s1", ConsentNo, consentNow()); err != nil {
		t.Fatalf("SetSessionConsent s1: %v", err)
	}
	if err := d.SetSessionTold("claude", "s1", "ask", consentNow()); err != nil {
		t.Fatalf("SetSessionTold s1: %v", err)
	}
	if err := d.SetSessionConsent("claude", "s2", ConsentNo, consentNow()); err != nil {
		t.Fatalf("SetSessionConsent s2: %v", err)
	}

	if err := d.ClearSessionConsent("claude", "s1"); err != nil {
		t.Fatalf("ClearSessionConsent: %v", err)
	}
	if c, err := d.SessionConsent("claude", "s1"); err != nil || c != ConsentUnset {
		t.Errorf("SessionConsent after clear = (%q, %v), want unset", c, err)
	}
	if _, ok, err := d.SessionTold("claude", "s1"); err != nil || ok {
		t.Errorf("SessionTold after clear = (ok %v, %v), want no baseline", ok, err)
	}
	if c, err := d.SessionConsent("claude", "s2"); err != nil || c != ConsentNo {
		t.Errorf("SessionConsent on the other session = (%q, %v), want no", c, err)
	}

	// Clearing an unseen session is a no-op, not an error.
	if err := d.ClearSessionConsent("claude", "s3"); err != nil {
		t.Errorf("ClearSessionConsent(unseen) = %v, want nil", err)
	}
}
