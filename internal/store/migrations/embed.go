// Package migrations contém o DDL versionado (0001 = DDL §3.3 da especificação).
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
