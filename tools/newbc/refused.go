package main

import (
	"fmt"
	"slices"
	"strings"
)

// sqlReserved are the words PostgreSQL 17 (17.12) does not take as an unquoted schema name, among the
// names the allowlist can spell:
//
//	select word from pg_get_keywords() where catcode in ('R','T') and word ~ '^[a-z][a-z0-9]*$' order by word
var sqlReserved = strings.Fields(`
all analyse analyze and any array as asc asymmetric authorization binary both case cast check collate
collation column concurrently constraint create cross default deferrable desc distinct do else end
except false fetch for foreign freeze from full grant group having ilike in initially inner intersect
into is isnull join lateral leading left like limit localtime localtimestamp natural not notnull null
offset on only or order outer overlaps placing primary references returning right select similar some
symmetric table tablesample then to trailing true union unique user using variadic verbose when where
window with
`)

// special are names the Go toolchain or protoc-gen-go treat on their own. That behaviour is fixed in
// those tools and cannot be derived from the files the generator writes, so it is listed here.
var special = map[string]string{
	"documentation": "go/build ignores the files of a package named documentation",
	"init":          "Go does not allow a package to be imported as init",
	"internal":      "Go restricts imports of an internal directory: the apps cannot import pkgs/internal, nor the other layers domain/internal",
	"vendor":        "Go reads a vendor path element as vendored code",
	"testdata":      "./... skips a testdata directory, so the domain tests would silently not run",
	"descriptor":    "protoc-gen-go renames a message field of this name, and the generated code no longer compiles",
	"marshal":       "protoc-gen-go renames a message field of this name, and the generated code no longer compiles",
	"reset":         "protoc-gen-go renames a message field of this name, and the generated code no longer compiles",
	"unmarshal":     "protoc-gen-go renames a message field of this name, and the generated code no longer compiles",
}

// checkSQL refuses a reserved word: the migration templates write the name unquoted (CREATE TABLE
// <name>.<name>s), which neither the build nor vet notices.
func checkSQL(name string) error {
	if slices.Contains(sqlReserved, name) {
		return fmt.Errorf("name %q is a reserved word in PostgreSQL: the BC's migrations use it unquoted as a schema name, which is a syntax error; pick another (for example \"ordering\" instead of \"order\")", name)
	}

	return nil
}

// checkSpecial refuses a name of special.
func checkSpecial(name string) error {
	if why, ok := special[name]; ok {
		return fmt.Errorf("name %q cannot be a bounded context: %s", name, why)
	}

	return nil
}
