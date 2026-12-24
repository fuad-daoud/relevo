package main

import "flag"

// verbEntry is one row of the verb registry: what an agent needs to drive a
// verb without reading the usage text. Every field is filled by hand; the
// tests keep the table and the dispatchers in step.
type verbEntry struct {
	Name    string   `json:"name"`
	Summary string   `json:"summary"`
	Args    string   `json:"args"`
	Flags   []string `json:"flags"`
	Output  string   `json:"output"`
	Exit    []int    `json:"exit"`
	Errors  []string `json:"errors"`
}

// installer adapts a flag installer to the plain func(*flag.FlagSet) shape the
// parity test walks this map with.
func installer[V any](f func(*flag.FlagSet) V) func(*flag.FlagSet) {
	return func(fs *flag.FlagSet) { f(fs) }
}

// verbFlagSets maps every registry entry to the one function that declares its
// flags. The parity rule is one installer per entry, both ways.
var verbFlagSets = map[string]func(*flag.FlagSet){
	"bind":               installer(bindFlagSet),
	"bugreport":          installer(bugreportFlagSet),
	"chain":              installer(chainFlagSet),
	"config":             installer(configShowFlagSet),
	"config agents":      installer(agentFlagSet),
	"config conflicts":   installer(configConflictsFlagSet),
	"config edit":        installer(configEditFlagSet),
	"config export":      installer(configExportFlagSet),
	"config get":         installer(configGetFlagSet),
	"config import":      installer(configImportFlagSet),
	"config init":        installer(initFlagSet),
	"config log":         installer(configLogFlagSet),
	"config repo":        installer(configRepoShowFlagSet),
	"config repo list":   installer(configRepoListFlagSet),
	"config repo set":    installer(configRepoSetFlagSet),
	"config repo unset":  installer(configRepoUnsetFlagSet),
	"config restore":     installer(configRestoreFlagSet),
	"config rollback":    installer(configRollbackFlagSet),
	"config secret":      configSecretFlagSet,
	"config secret list": installer(configSecretListFlagSet),
	"config secret rm":   installer(configSecretRmFlagSet),
	"config secret set":  installer(configSecretSetFlagSet),
	"config server":      configServerFlagSet,
	"config server add":  installer(clientAddServerFlagSet),
	"config server key":  installer(configServerKeyFlagSet),
	"config server list": installer(serversFlagSet),
	"config server rm":   installer(clientRmServerFlagSet),
	"config set":         installer(configSetFlagSet),
	"config unset":       installer(configUnsetFlagSet),
	"convert":            installer(convertFlagSet),
	"daemon":             installer(daemonFlagSet),
	"db":                 dbFlagSet,
	"db query":           installer(dbQueryFlagSet),
	"db relabel":         installer(dbRelabelFlagSet),
	"db rename-repo":     installer(dbRenameRepoFlagSet),
	"doctor":             installer(doctorFlagSet),
	"done":               installer(doneFlagSet),
	"gate":               installer(gateFlagSet),
	"help":               installer(helpFlagSet),
	"history":            installer(historyFlagSet),
	"machine":            machineFlagSet,
	"machine collect":    installer(machineCollectFlagSet),
	"machine invite":     installer(machineInviteFlagSet),
	"machine join":       installer(machineJoinFlagSet),
	"machine list":       installer(machineListFlagSet),
	"machine remove":     installer(machineRemoveFlagSet),
	"machine renew":      installer(machineRenewFlagSet),
	"machine rename":     installer(machineRenameFlagSet),
	"mastermind":         mastermindFlagSet,
	"mastermind disable": installer(mastermindDisableFlagSet),
	"mastermind enable":  installer(mastermindEnableFlagSet),
	"mastermind forget":  installer(mastermindForgetFlagSet),
	"mastermind guide":   installer(mastermindGuideFlagSet),
	"mastermind init":    installer(mastermindInitFlagSet),
	"mastermind list":    installer(mastermindListFlagSet),
	"mastermind notice":  installer(mastermindNoticeFlagSet),
	"mastermind rename":  installer(mastermindRenameFlagSet),
	"mastermind reset":   installer(mastermindResetFlagSet),
	"mcp":                installer(mcpFlagSet),
	"push":               installer(pushFlagSet),
	"send":               installer(sendFlagSet),
	"serve":              serveRunFlagSet,
	"serve clients":      installer(serveClientsFlagSet),
	"serve enroll":       installer(serveEnrollFlagSet),
	"serve fingerprint":  installer(serveFingerprintFlagSet),
	"serve gc":           installer(serveGCFlagSet),
	"serve init":         installer(serveInitFlagSet),
	"serve reassign":     installer(serveReassignFlagSet),
	"serve remove-stray": installer(serveRemoveStrayFlagSet),
	"serve revoke":       installer(serveRevokeFlagSet),
	"serve status":       serveStatusFlagSet,
	"serve unbind":       installer(serveUnbindFlagSet),
	"service":            serviceFlagSet,
	"service install":    installer(serviceInstallFlagSet),
	"service uninstall":  installer(serviceUninstallFlagSet),
	"setup":              installer(setupFlagSet),
	"show":               installer(showFlagSet),
	"status":             installer(statusFlagSet),
	"stop":               installer(stopFlagSet),
	"unbind":             installer(unbindFlagSet),
	"update":             installer(updateFlagSet),
	"version":            installer(versionFlagSet),
	"wait":               installer(waitFlagSet),
}

// versionFlagSet declares version's flags: --json selects the document. The
// parity test demands exactly one installer per entry.
func versionFlagSet(fs *flag.FlagSet) *versionFlagValues {
	v := &versionFlagValues{}
	v.asJSON = fs.Bool("json", false, "print the version as a JSON document")
	return v
}

func registryEntry(name string) (verbEntry, bool) {
	for _, e := range registry {
		if e.Name == name {
			return e, true
		}
	}
	return verbEntry{}, false
}

// registryDocument is the machine description of the surface: the registry
// plus the error catalog.
func registryDocument() registryDoc {
	return registryDoc{
		Tool:    "relevo",
		Version: 1,
		Build:   buildVersion(),
		Verbs:   registry,
		Errors:  catalogDocument(),
	}
}

// registryDoc is the shape of the whole `help --json` document.
type registryDoc struct {
	Tool    string                `json:"tool"`
	Version int                   `json:"version"`
	Build   string                `json:"build"`
	Verbs   []verbEntry           `json:"verbs"`
	Errors  map[string]catalogDoc `json:"errors"`
}

// catalogDoc is one catalog row in the document: the exit a code earns and
// the command that usually comes next, empty where there is none.
type catalogDoc struct {
	Exit int    `json:"exit"`
	Next string `json:"next"`
}

func catalogDocument() map[string]catalogDoc {
	doc := make(map[string]catalogDoc, len(catalog))
	for code, entry := range catalog {
		doc[string(code)] = catalogDoc{Exit: entry.exit, Next: entry.next}
	}
	return doc
}
