package entry

import (
	"net/url"
	"strings"
)

// Remote returns what the other machines are told of a repository's remote: its URL
// without a login and without the parts that only a request has. It is empty where the
// remote is a directory of one machine, or of a form that nothing is known of.
//
// A stored URL is not enough of a proof: a row may be from a time before its login was
// left out.
func Remote(stored string) string {
	if !strings.Contains(stored, "://") {
		return scpRemote(stored)
	}
	u, err := url.Parse(stored)
	if err != nil || u.Host == "" || u.Scheme == "file" {
		return ""
	}
	if u.User == nil && !strings.ContainsAny(stored, "?#") {
		return stored
	}
	u.User, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", false, "", ""
	return u.String()
}

// scpRemote is Remote for the form [user@]host:path. git takes everything with a slash
// before its first colon for a directory, one letter before the colon is a drive of
// Windows, and two colons name a program with its arguments.
func scpRemote(stored string) string {
	host, path, ok := strings.Cut(stored, ":")
	host = host[strings.LastIndexByte(host, '@')+1:]
	if !ok || len(host) < 2 || strings.ContainsAny(host, `/\`) || strings.HasPrefix(path, ":") {
		return ""
	}
	return host + ":" + path
}
