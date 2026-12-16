// Package migrations contains the versioned DDL (0001 = DDL §3.3 of the specification).
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
