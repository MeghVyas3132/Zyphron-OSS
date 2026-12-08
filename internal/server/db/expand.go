package db

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	contractComment = regexp.MustCompile(`(?m)^\s*--\s*contract:\s*\S+`)
	sqlComment      = regexp.MustCompile(`--[^\n]*`)
	// Any DROP (COLUMN is optional in Postgres) except relaxing NOT NULL; any
	// RENAME; any type change, with or without the COLUMN keyword.
	drops       = regexp.MustCompile(`(?i)\bdrop\s+(\w+)`)
	contracting = regexp.MustCompile(`(?i)\brename\b|\balter\s+(column\s+)?"?[\w.]+"?\s+(set\s+data\s+)?type\b`)
)

// expandOnly refuses a migration that removes, renames or retypes something
// unless it carries `-- contract: <release that stopped using it>`: during a
// self-deploy the previous server runs against the new schema.
func expandOnly(name, sql string) error {
	if contractComment.MatchString(sql) {
		return nil
	}
	code := sqlComment.ReplaceAllString(sql, "")
	for _, d := range drops.FindAllStringSubmatch(code, -1) {
		if !strings.EqualFold(d[1], "not") {
			return contracts(name, d[0])
		}
	}
	if m := contracting.FindString(code); m != "" {
		return contracts(name, m)
	}
	return nil
}

func contracts(name, m string) error {
	return fmt.Errorf("%s: %q contracts the schema the previous server still uses; add `-- contract: <release>` "+
		"once no running release needs it (expand now, contract later)", name, strings.ToLower(m))
}
