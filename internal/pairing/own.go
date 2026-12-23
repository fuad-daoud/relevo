package pairing

import "github.com/fuad-daoud/relevo/internal/db"

// OwnSecrets are the secrets that other machines know this one by. A machine that becomes a
// new one takes none of them along.
var OwnSecrets = []string{db.ClientKey, oldClientKey, tlsCertSecret, tlsKeySecret}
