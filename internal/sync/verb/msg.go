package verb

// The sync verbs. They are a closed set: a name that is not one of them is
// refused rather than guessed at.
const (
	SyncVerbEnable  = "enable"
	SyncVerbDisable = "disable"
	SyncVerbPush    = "push"
	SyncVerbPull    = "pull"
	SyncVerbRetry   = "retry"
	// SyncVerbReconcile compares this origin's file against the log. It only
	// previews: the result's Report is the differences, and nothing is appended.
	SyncVerbReconcile = "reconcile"
	// SyncVerbUnlock derives the sync key from the passphrase in the raw
	// tail and stores it when it matches the remote's check.
	SyncVerbUnlock = "unlock"
	// SyncVerbRekey rotates the log's key to a new epoch. The current and the
	// new passphrase ride the raw tail, current first, behind the two
	// lengths on the header -- a tail that splits from the end carries both,
	// and neither ever reaches argv, a log or an error.
	SyncVerbRekey = "rekey"
	// SyncVerbAttempt asks for an attempt now rather than at the
	// end of the export debounce. A client that has just written something worth
	// the other machines seeing in seconds sends this instead of waiting for
	// the window.
	SyncVerbAttempt = "attempt"
)

// The refusal codes a SyncResult carries. They are a closed set and every one is
// fixed text written in this repository: the verb names the class and the
// caller maps it onto its own exit code, so a failure is never classified by
// reading prose, and no remote-chosen body and no credential can reach a
// message. A new class is added here rather than invented at a call site.
const (
	// SyncCodeInvalid is a refusal the caller cannot fix by reading a message:
	// a malformed section, a missing opener, a build with no sync driver.
	SyncCodeInvalid = "invalid"
	// SyncCodeNoToken is an enable with no token on either route.
	SyncCodeNoToken = "no_token"
	// SyncCodeNoRemote is an enable that named no remote on either route.
	SyncCodeNoRemote = "no_remote"
	// SyncCodeNoR2 is an enable with no complete set of bucket credentials
	// from its flags or the stored ones.
	SyncCodeNoR2           = "no_r2"
	SyncCodeAlreadyEnabled = "already_enabled"
	// SyncCodeRemoteConflict is a --url that contradicts the stored remote.
	SyncCodeRemoteConflict = "remote_conflict"
	// SyncCodePreflightRefused is the enable preflight's own answer: the checks
	// that decide whether this database may leave the machine.
	SyncCodePreflightRefused = "preflight_refused"
	// SyncCodeAuthRefused is the one failure a retry cannot fix: the remote
	// rejected this installation's token.
	SyncCodeAuthRefused = "auth_refused"
	// SyncCodeRemoteUnreachable is a remote that did not answer in the bound.
	SyncCodeRemoteUnreachable = "remote_unreachable"
	// SyncCodeContended is the local database refusing a bounded step because it
	// was busy: the write slot was held, or a connection was not free. What held
	// it is a writer that ends on its own, so a retry answers this and a defect
	// report does not.
	SyncCodeContended = "contended"
	// SyncCodeRemoteRefused is a remote that refused a statement of this
	// machine's change set -- a constraint it enforces that the rows reached it
	// in an order it cannot apply. The remote is answering rather than failing,
	// so the caller's way out is a change set this machine can push and not a
	// defect report.
	SyncCodeRemoteRefused = "remote_refused"
	// SyncCodeRemoteSchemaMissing is a remote with no table for the rows this
	// machine is pushing: the engine never taught it this database's schema. It
	// is its own class because the fix is a different one from a constraint
	// refusal -- DDL over the sync connection rather than a re-recorded row --
	// and a reader sent to `relevo bugreport` for it would be reporting a driver
	// boundary as a defect.
	SyncCodeRemoteSchemaMissing = "remote_schema_missing"
	// SyncCodeOverQuota is a join estimated to use more Turso traffic than the
	// month has left; --yes joins anyway.
	SyncCodeOverQuota = "over_quota"
	// SyncCodeBucketRefused is a bucket that turned this machine's R2 credentials
	// down. It is its own class because the way out is the key, or waiting for a
	// new one to work, and neither is a defect report.
	SyncCodeBucketRefused = "bucket_refused"
	// SyncCodeBackingOff is a verb refused because the breaker is waiting out
	// the delay a stopped worker earned. It is its own class rather than a
	// share of contended because that delay is the whole answer: nothing else
	// was holding the call, this machine's own backoff was, and it ends on its
	// own. The reader's way out is the retry verb, not a defect report.
	SyncCodeBackingOff = "backing_off"
	// SyncCodeNoKDF is a plain unlock against a remote that holds no key yet;
	// `relevo db sync unlock --new` creates it.
	SyncCodeNoKDF = "no_kdf"
	// SyncCodeWrongPassphrase is an unlock whose key does not match the
	// remote's check.
	SyncCodeWrongPassphrase = "wrong_passphrase"
	// SyncCodeMachineLocked is a rekey on a machine that holds no sync key; it
	// must unlock with the current passphrase first.
	SyncCodeMachineLocked = "machine_locked"
	// SyncCodeEpochRace is a rekey another machine won: the remote's epoch
	// moved before this caller's transaction landed, so nothing of this
	// caller's was written and its key is an old one now.
	SyncCodeEpochRace = "epoch_race"
	// SyncCodeInternal is a failure with no class of its own -- the daemon's
	// own bug, or a hook that panicked or reported nothing.
	SyncCodeInternal = "internal"
)

// SyncVerb is one request to run a sync verb.
//
// The token travels in the raw tail beside it and never in this struct: a field
// that never holds the value is a rule that cannot be forgotten by an error or a
// log line that formats the request.
type SyncVerb struct {
	// Verb is one of the SyncVerb names above.
	Verb string `json:"verb"`
	// RemoteURL is the remote `--url` named, empty when the flag was not passed.
	// The remote already stored is read from the machine-local file.
	RemoteURL string `json:"remote_url,omitempty"`
	// TimeoutMS bounds the verb's network work in milliseconds. Zero selects
	// the package default.
	TimeoutMS int64 `json:"timeout_ms,omitempty"`
	// R2Endpoint, R2Bucket and R2KeyID are an enable's bucket flags, empty when
	// not passed; the enable falls back to the stored value field by field.
	R2Endpoint string `json:"r2_endpoint,omitempty"`
	R2Bucket   string `json:"r2_bucket,omitempty"`
	R2KeyID    string `json:"r2_key_id,omitempty"`
	// R2SecretLen is how many bytes at the end of the raw tail are the bucket
	// secret; the rest is the token. Both ride the tail because it
	// is never logged or echoed.
	R2SecretLen int `json:"r2_secret_len,omitempty"`
	// PassphraseLen is how many bytes before the bucket secret are the
	// passphrase. It rides with the two lengths above rather than beside them
	// because the tail is split from the end, in one place, and a third secret
	// that split somewhere else is a length that could name the wrong bytes.
	PassphraseLen int `json:"passphrase_len,omitempty"`
	// NewPassphraseLen is how many bytes at the end of a rekey's tail are the
	// new passphrase, behind the current one the PassphraseLen names. Two
	// secrets on one tail split from the end in one place, so neither length
	// can name the other's bytes.
	NewPassphraseLen int `json:"new_passphrase_len,omitempty"`
	// Join says this enable carries a join code rather than a hand-entered
	// remote. The code was parsed on the client side, which is a pure function
	// reaching no network, so what arrives is the remote and the token it named.
	//
	// What it changes on this side is the enable's shape: the bucket credentials
	// a plain enable must be given arrive through the secrets document instead,
	// so the preflight's unconditional no-R2 refusal does not apply and the
	// enable has nothing to hold against a wrong passphrase.
	Join bool `json:"join,omitempty"`
	// Yes joins past the quota guard's refusal.
	Yes bool `json:"yes,omitempty"`
	// AdoptAs makes an enable continue as that installation instead of joining
	// under the machine's own identity.
	AdoptAs string `json:"adopt_as,omitempty"`
	// DryRun asks a reconcile to report what it would append and append
	// nothing. A reconcile without it is refused.
	DryRun bool `json:"dry_run,omitempty"`
	// New lets an unlock create the key material where the remote holds none.
	New bool `json:"new,omitempty"`
	// Rebuild asks the retry verb to move the replica aside before the next
	// attempt, ignoring the window an automatic rebuild waits out: it is the
	// human's answer to a replica the machine latched on.
	Rebuild bool `json:"rebuild,omitempty"`
}

// SyncResult is the answer to one verb: what the run did, in the shape
// the caller reports. It carries no credential on any field -- TokenPresent is a
// bool precisely so a caller can say whether a token exists without a way to
// say what it was.
type SyncResult struct {
	// OK is whether the verb completed. A refusal sets it false and carries a
	// Code the caller maps, so the classification happens where the codes live
	// rather than in prose a reader has to decode.
	OK bool `json:"ok"`
	// Code is the refusal class, empty on success. It is one of the sync
	// sentinels' names rather than free text, so a verb never chooses how a
	// caller reads a failure.
	Code string `json:"code,omitempty"`
	// Message is the refusal's own text. Every one of these is fixed text
	// written in this repository; none of them is the token and none of them is
	// a body the remote chose.
	Message string `json:"message,omitempty"`
	// TokenPresent says whether a token is stored, never what it holds.
	TokenPresent bool `json:"token_present,omitempty"`
	// Applied is whether a pull rebased anything.
	Applied bool `json:"applied,omitempty"`
	// Holds are the held origins and gaps a pull found, each in the importer's
	// own sentence.
	Holds []string `json:"holds,omitempty"`
	// RemoteURL is the remote the enable stored.
	RemoteURL string `json:"remote_url,omitempty"`
	// Steps is the order a disable took, which is its contract.
	Steps []string `json:"steps,omitempty"`
	// FinalPush is whether the best-effort final export landed.
	FinalPush bool `json:"final_push"`
	// Warning is what a disable's final export hit, kept as a warning rather
	// than a failure.
	Warning string `json:"warning,omitempty"`
	// Report is a verb's rendered text answer: a reconcile preview.
	Report string `json:"report,omitempty"`
	// Created is whether an unlock created the remote's key material.
	Created bool `json:"created,omitempty"`
	// Sending is whether an unlock left this machine's history still to be sent.
	Sending bool `json:"sending,omitempty"`
	// Aside is the folder a `retry --rebuild` moved the replica's copy into,
	// so the answer names the evidence; empty when nothing was moved.
	Aside string `json:"aside,omitempty"`
}

// VerbError is what a caller classifies a failed verb by. The message is the
// result's own, which is fixed text written in this repository; the token is in
// neither, because it was never on either side of a message.
//
// A nil or successful result is nil, so a caller can classify unconditionally
// on the line after the call rather than branching first.
func VerbError(res *SyncResult) error {
	if res == nil || res.OK {
		return nil
	}
	return &VerbRefusal{Code: res.Code, Message: res.Message}
}

// VerbRefusal is a failed sync verb as a caller sees it: the code it maps and
// the fixed text it shows.
//
// The Message is deliberately a field rather than text baked into the type, and
// it carries whatever the result carried. What keeps that safe is upstream: the
// verb only ever writes a message from the closed set of SyncCode names, and
// never a credential.
type VerbRefusal struct {
	Code    string
	Message string
}

func (v *VerbRefusal) Error() string { return v.Message }
