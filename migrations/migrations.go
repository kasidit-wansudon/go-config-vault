// Package migrations holds the schema of the MySQL backend.
package migrations

import _ "embed"

//go:embed mysql_up.sql
var MySQL string
