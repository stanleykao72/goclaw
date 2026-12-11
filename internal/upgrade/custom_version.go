package upgrade

// Custom (fork-only) migration line.
//
// The fork keeps its own migrations in migrations_custom/ with an independent
// version table, so upstream migration numbers never collide with them.
// This file is deliberately separate from version.go (upstream-owned).

// CustomRequiredSchemaVersion is the highest migration in migrations_custom/
// that this binary requires. Bump it when adding a custom migration.
const CustomRequiredSchemaVersion uint = 3

const (
	// MainMigrationsTable is golang-migrate's default version table (upstream line).
	MainMigrationsTable = "schema_migrations"
	// CustomMigrationsTable is the version table of the custom line.
	CustomMigrationsTable = "schema_migrations_custom"
	// customProbeTable is a table created by the first custom migration; its
	// presence on a database without a recorded custom version marks a database
	// that carried the custom objects before the two-line split.
	customProbeTable = "nlm_notebooks"
	// legacyCustomMainVersion is the upstream-line version a pre-split database
	// reports: 80 upstream + 3 custom files numbered 081-083 in the same line.
	legacyCustomMainVersion uint = 83
)
