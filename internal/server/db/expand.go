package db

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	contractComment = regexp.MustCompile(`(?m)^\s*--\s*contract:\s*\S+`)
	sqlComment      = regexp.MustCompile(`--[^\n]*`)
	contracting     = regexp.MustCompile(`(?i)\bdrop\s+(column|table|index|constraint|type|view|schema|default)\b|\brename\b|\balter\s+column\s+\S+\s+(set\s+data\s+)?type\b`)
)

// expandOnly refuses a migration that removes, renames or retypes something
// unless it carries `-- contract: <release that stopped using it>`: during a
// self-deploy the previous server runs against the new schema.
func expandOnly(name, sql string) error {
	if contractComment.MatchString(sql) {
		return nil
	}
	if m := contracting.FindString(sqlComment.ReplaceAllString(sql, "")); m != "" {
		return fmt.Errorf("%s: %q contracts the schema the previous server still uses; add `-- contract: <release>` "+
			"once no running release needs it (expand now, contract later)", name, strings.ToLower(m))
	}
	return nil
}
