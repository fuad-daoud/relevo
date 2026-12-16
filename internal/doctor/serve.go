package doctor

import (
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"path/filepath"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
)

// ServeChecks evaluates the health of a relevo serve installation. It runs
// when the machine database holds the serve.tls.key secret; the state check
// probes the root the running daemon's serve.daemon row names, or serveRoot
// when there is none, so the rows show on a box started with a non-default
// --state. refused is why relevo serve would not start, nil when it would.
func ServeChecks(env Env, d *db.DB, serveRoot string, now time.Time, refused error) []Check {
	if d == nil {
		return nil
	}
	// Every row below is this machine's, so the checks bind the machine-local
	// file: read off the shared handle they would report a machine that
	// serves nothing.
	d = d.LocalOrSelf()
	if _, ok, err := d.SecretGet("serve.tls.key"); err != nil || !ok {
		return nil
	}

	root := serveRoot
	if p, ok, err := db.ReadDaemonPointer(d); err == nil && ok && p.Root != "" {
		root = p.Root
	}

	checks := []Check{serveCertificateCheck(d, now), serveClientsCheck(d)}
	if refused != nil {
		checks = append(checks, Check{Group: "serve", Name: "isolation", Severity: SevFail,
			Detail: refused.Error(), Fix: "relevo config unset policy.serve.isolation"})
	}
	return append(checks, serveStateCheck(env, root))
}

func serveCertificateCheck(d *db.DB, now time.Time) Check {
	c := Check{Group: "serve", Name: "certificate"}
	unreadable := func() Check {
		c.Severity, c.Detail, c.Fix = SevFail, "unreadable", "relevo serve init"
		return c
	}

	rawCrt, ok, err := d.SecretGet("serve.tls.cert")
	if err != nil || !ok {
		return unreadable()
	}
	block, _ := pem.Decode(rawCrt)
	if block == nil {
		return unreadable()
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return unreadable()
	}

	switch {
	case now.After(cert.NotAfter):
		c.Severity, c.Detail, c.Fix = SevFail, "expired", "relevo serve init"
	case cert.NotAfter.Before(now.Add(30 * 24 * time.Hour)):
		c.Severity, c.Detail = SevWarn, fmt.Sprintf("expires %s", cert.NotAfter.Format("2006-01-02"))
	default:
		c.Severity, c.Detail = SevOK, fmt.Sprintf("valid until %s", cert.NotAfter.Format("2006-01-02"))
	}
	return c
}

func serveClientsCheck(d *db.DB) Check {
	c := Check{Group: "serve", Name: "clients"}
	noneEnrolled := func() Check {
		c.Severity, c.Detail, c.Fix = SevWarn, "none enrolled", "relevo serve enroll --label <name> --key <line>"
		return c
	}

	active, present, err := serveClientCount(d)
	switch {
	case err != nil && present:
		c.Severity, c.Detail, c.Fix = SevFail, "parse error", "fix the serve.clients row in the database"
		return c
	case err != nil:
		c.Severity, c.Detail = SevFail, err.Error()
		return c
	case !present:
		return noneEnrolled()
	}

	switch active {
	case 0:
		return noneEnrolled()
	case 1:
		c.Severity, c.Detail = SevOK, "1 enrolled"
	default:
		c.Severity, c.Detail = SevOK, fmt.Sprintf("%d enrolled", active)
	}
	return c
}

// serveClientCount reports the number of active clients, whether the row
// was present at all, and any read or parse error. A malformed row is an
// error, so a broken registry can never read as a clean zero.
func serveClientCount(d *db.DB) (active int, present bool, err error) {
	raw, ok, err := d.KVGet("serve.clients")
	if err != nil || !ok {
		return 0, false, err
	}
	var list []struct {
		RevokedAt time.Time `json:"revoked_at,omitempty"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return 0, true, err
	}
	for _, cl := range list {
		if cl.RevokedAt.IsZero() {
			active++
		}
	}
	return active, true, nil
}

func serveStateCheck(env Env, root string) Check {
	c := Check{Group: "serve", Name: "state"}
	if err := env.Stat(root); err != nil {
		c.Severity, c.Detail, c.Fix = SevFail, err.Error(), "relevo serve init"
		return c
	}
	if err := env.Probe(filepath.Join(root, "bindings")); err != nil {
		c.Severity, c.Detail = SevFail, fmt.Sprintf("not writable: %v", err)
		return c
	}
	c.Severity, c.Detail = SevOK, "bindings writable"
	return c
}
