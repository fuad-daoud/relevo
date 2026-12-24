package main

var registryDBVerbs = []verbEntry{
	{
		Name:    "db",
		Summary: "read the shared database without opening it as a writer (query), repair a renamed remote (rename-repo), or set feature labels on finished bindings (relabel)",
		Args:    "query|rename-repo|relabel",
		Flags:   []string{"--adopt-cwd", "--binding", "--dry-run", "--feature", "--file", "--from", "--json", "--limit", "--max-bytes", "--overwrite", "--timeout", "--to"},
		Exit:    []int{0, 1, 2},
		Errors:  []string{"conflict", "internal", "refused", "usage"},
	},
	{
		Name:    "db query",
		Summary: "run one read-only SQL statement against the shared database",
		Args:    "<SQL> [--json] [--limit N] [--timeout D] [--max-bytes N]",
		Flags:   []string{"--json", "--limit", "--max-bytes", "--timeout"},
		Output:  "json:{columns,rows}",
		Exit:    []int{0, 1, 2},
		Errors:  []string{"conflict", "internal", "refused", "usage"},
	},
	{
		Name:    "db relabel",
		Summary: "set the feature label of finished bindings by id, from a file or one --binding; a different existing label is kept unless --overwrite",
		Args:    "(--file <tsv> | --binding <id> --feature <label>) [--overwrite] [--dry-run] [--json]",
		Flags:   []string{"--binding", "--dry-run", "--feature", "--file", "--json", "--overwrite"},
		Output:  "json:{dry_run,requested,labelled,unchanged,skipped_labelled,records_rewritten}",
		Exit:    []int{0, 1, 2},
		Errors:  []string{"conflict", "internal", "refused", "usage"},
	},
	{
		Name:    "db rename-repo",
		Summary: "fold a renamed remote's repo row into the new URL's row, or rename it, and rewrite the tickets and records naming the old owner/repo",
		Args:    "--from <url> --to <url> [--adopt-cwd <prefix>]... [--dry-run] [--json]",
		Flags:   []string{"--adopt-cwd", "--dry-run", "--from", "--json", "--to"},
		Output:  "json:{dry_run,from,to,repos_merged,repos_renamed,bindings_repointed,tickets_rewritten,bindings_adopted,records_rewritten}",
		Exit:    []int{0, 1, 2},
		Errors:  []string{"conflict", "internal", "refused", "usage"},
	},
}
