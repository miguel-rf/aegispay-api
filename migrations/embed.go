package migrations

import _ "embed"

// Migration represents a versioned SQL DDL migration applied once and tracked in schema_migrations.
type Migration struct {
	Version string
	SQL     string
}

//go:embed 001_init.sql
var initSQL string

//go:embed 002_hardening.sql
var hardeningSQL string

// All returns the ordered list of versioned schema migrations.
func All() []Migration {
	return []Migration{
		{Version: "001_init", SQL: initSQL},
		{Version: "002_hardening", SQL: hardeningSQL},
	}
}
