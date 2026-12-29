package migrations

import _ "embed"

// InitSQL contains the embedded idempotent PostgreSQL schema migration.
//
//go:embed 001_init.sql
var InitSQL string
