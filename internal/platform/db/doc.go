// Package db holds the Postgres pool, the transaction helper, the per-request setting of the clinic id for row-level security, and the migration runner.
//
// Shared library. It imports no module and not internal/wiring.
package db
