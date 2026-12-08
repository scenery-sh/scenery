package contractproof

import (
	"fmt"
	"sort"
	"strings"

	"scenery.sh/internal/postgresdb"
)

type migrationKey struct {
	service  string
	revision int
}

func checkSQLMigrationsRollingUpgrade(baseline, current []MigrationFile) (int, []Finding, error) {
	baseByKey := make(map[migrationKey]MigrationFile, len(baseline))
	for _, m := range baseline {
		baseByKey[migrationKey{service: m.Service, revision: m.Revision}] = m
	}
	currByKey := make(map[migrationKey]MigrationFile, len(current))
	for _, m := range current {
		currByKey[migrationKey{service: m.Service, revision: m.Revision}] = m
	}

	var findings []Finding
	checked := 0

	// 1. Verify immutability of already-shipped migrations on baseline.
	baseKeys := make([]migrationKey, 0, len(baseByKey))
	for k := range baseByKey {
		baseKeys = append(baseKeys, k)
	}
	sort.Slice(baseKeys, func(i, j int) bool {
		if baseKeys[i].service != baseKeys[j].service {
			return baseKeys[i].service < baseKeys[j].service
		}
		return baseKeys[i].revision < baseKeys[j].revision
	})
	for _, k := range baseKeys {
		checked++
		oldM := baseByKey[k]
		newM, exists := currByKey[k]
		if !exists {
			findings = append(findings, Finding{
				Category:   "sql_migration",
				Rule:       "sql_migration_deleted",
				Code:       DiagnosticSQLMigration,
				Severity:   "error",
				Subject:    oldM.Path,
				Message:    fmt.Sprintf("shipped SQL migration %s (service %s, revision %04d) was deleted", oldM.Path, oldM.Service, oldM.Revision),
				Suggestion: "Never delete already-applied migrations; add a new forward migration instead.",
			})
			continue
		}
		if oldM.Checksum != newM.Checksum {
			findings = append(findings, Finding{
				Category:   "sql_migration",
				Rule:       "sql_migration_mutated",
				Code:       DiagnosticSQLMigration,
				Severity:   "error",
				Subject:    newM.Path,
				Message:    fmt.Sprintf("shipped SQL migration %s (service %s, revision %04d) was modified after landing on baseline", newM.Path, newM.Service, newM.Revision),
				Suggestion: "Restore the original migration file and add a new numbered migration for schema changes.",
				Details:    map[string]any{"baseline_checksum": oldM.Checksum, "current_checksum": newM.Checksum},
			})
		}
		if oldM.Path != newM.Path {
			findings = append(findings, Finding{
				Category:   "sql_migration",
				Rule:       "sql_migration_renamed",
				Code:       DiagnosticSQLMigration,
				Severity:   "error",
				Subject:    newM.Path,
				Message:    fmt.Sprintf("shipped SQL migration %04d for service %s was renamed from %s to %s", newM.Revision, newM.Service, oldM.Path, newM.Path),
				Suggestion: "Keep shipped migration filenames unchanged so the migration ledger stays consistent.",
			})
		}
	}

	// 2. Analyze every newly added migration for rolling-upgrade hazards.
	currKeys := make([]migrationKey, 0, len(currByKey))
	for k := range currByKey {
		if _, existed := baseByKey[k]; !existed {
			currKeys = append(currKeys, k)
		}
	}
	sort.Slice(currKeys, func(i, j int) bool {
		if currKeys[i].service != currKeys[j].service {
			return currKeys[i].service < currKeys[j].service
		}
		return currKeys[i].revision < currKeys[j].revision
	})
	for _, k := range currKeys {
		checked++
		m := currByKey[k]
		stmtFindings, err := analyzeNewMigrationSQL(m)
		if err != nil {
			findings = append(findings, Finding{
				Category: "sql_migration",
				Rule:     "sql_migration_invalid",
				Code:     DiagnosticSQLMigration,
				Severity: "error",
				Subject:  m.Path,
				Message:  fmt.Sprintf("SQL migration %s could not be analyzed: %v", m.Path, err),
			})
			continue
		}
		findings = append(findings, stmtFindings...)
	}

	return checked, findings, nil
}

// analyzeNewMigrationSQL inspects a newly added SQL migration for destructive
// or lock-heavy DDL that breaks zero-downtime rolling upgrades.
func analyzeNewMigrationSQL(m MigrationFile) ([]Finding, error) {
	// Validate balanced SQL comments/literals via Scenery's canonical masker first.
	if _, err := postgresdb.MaskMigrationSQL(m.SQL); err != nil {
		return nil, err
	}
	// Strip comments and string/dollar-quoted literals while keeping identifiers
	// (including double-quoted identifiers) intact for accurate table tracking.
	cleaned := maskSQLCommentsAndStrings(m.SQL)

	// Track tables created earlier in this same migration so DDL against brand-new
	// tables (which old pods cannot yet reference) does not trigger false positives.
	newTables := map[string]bool{}
	var findings []Finding

	for _, stmt := range strings.Split(cleaned, ";") {
		tokens := tokenizeSQL(stmt)
		if len(tokens) == 0 {
			continue
		}

		first := strings.ToUpper(tokens[0])
		switch first {
		case "CREATE":
			if tbl, ok := parseCreateTableTarget(tokens); ok {
				newTables[tbl] = true
				continue
			}
			if idxTbl, concurrent, ok := parseCreateIndexTarget(tokens); ok {
				if !concurrent && !newTables[idxTbl] {
					findings = append(findings, Finding{
						Category:   "sql_migration",
						Rule:       "sql_index_lock_risk",
						Code:       DiagnosticSQLMigration,
						Severity:   "warning",
						Subject:    m.Path,
						Message:    fmt.Sprintf("CREATE INDEX on existing table %q without CONCURRENTLY acquires a SHARE lock blocking writes during migration", idxTbl),
						Suggestion: "Avoid blocking writes on hot tables during rolling upgrades or ensure the table is small.",
					})
				}
			}

		case "DROP":
			if len(tokens) >= 2 {
				second := strings.ToUpper(tokens[1])
				switch second {
				case "TABLE":
					findings = append(findings, Finding{
						Category:   "sql_migration",
						Rule:       "sql_unsafe_drop_table",
						Code:       DiagnosticSQLMigration,
						Severity:   "error",
						Subject:    m.Path,
						Message:    fmt.Sprintf("%s contains DROP TABLE; running application pods from baseline may still query this table", m.Path),
						Suggestion: "Stop reading/writing the table in code first, deploy, and drop the table in a subsequent release.",
					})
				case "SCHEMA":
					findings = append(findings, Finding{
						Category:   "sql_migration",
						Rule:       "sql_unsafe_drop_schema",
						Code:       DiagnosticSQLMigration,
						Severity:   "error",
						Subject:    m.Path,
						Message:    fmt.Sprintf("%s contains DROP SCHEMA; this breaks live connections from baseline pods", m.Path),
						Suggestion: "Retire schema consumers first before dropping a schema.",
					})
				}
			}

		case "TRUNCATE":
			findings = append(findings, Finding{
				Category:   "sql_migration",
				Rule:       "sql_unsafe_truncate",
				Code:       DiagnosticSQLMigration,
				Severity:   "error",
				Subject:    m.Path,
				Message:    fmt.Sprintf("%s contains TRUNCATE; this acquires ACCESS EXCLUSIVE lock and destroys live table data", m.Path),
				Suggestion: "Avoid TRUNCATE in rolling-upgrade migrations.",
			})

		case "ALTER":
			if len(tokens) >= 3 && strings.ToUpper(tokens[1]) == "TABLE" {
				tbl, restStart := parseAlterTableTarget(tokens)
				if tbl != "" && newTables[tbl] {
					continue
				}
				findings = append(findings, analyzeAlterTableActions(m.Path, tbl, tokens[restStart:])...)
			}
		}
	}

	return findings, nil
}

// maskSQLCommentsAndStrings replaces SQL comments, single-quoted string literals,
// and dollar-quoted bodies with spaces while keeping identifiers intact.
func maskSQLCommentsAndStrings(script string) string {
	out := []byte(script)
	blank := func(start, end int) {
		for i := start; i < end; i++ {
			if out[i] != '\n' {
				out[i] = ' '
			}
		}
	}
	for i := 0; i < len(script); {
		start := i
		switch {
		case strings.HasPrefix(script[i:], "--"):
			for i < len(script) && script[i] != '\n' {
				i++
			}
			blank(start, i)
		case strings.HasPrefix(script[i:], "/*"):
			i += 2
			depth := 1
			for i < len(script) && depth > 0 {
				switch {
				case strings.HasPrefix(script[i:], "/*"):
					depth++
					i += 2
				case strings.HasPrefix(script[i:], "*/"):
					depth--
					i += 2
				default:
					i++
				}
			}
			blank(start, i)
		case script[i] == '\'':
			escaped := i > 0 && (script[i-1] == 'E' || script[i-1] == 'e')
			i++
			for i < len(script) {
				if escaped && script[i] == '\\' {
					i += 2
					continue
				}
				if script[i] == '\'' {
					i++
					if i < len(script) && script[i] == '\'' {
						i++
						continue
					}
					break
				}
				i++
			}
			blank(start, i)
		case script[i] == '$':
			end := i + 1
			for end < len(script) && (script[end] == '_' || (script[end] >= 'a' && script[end] <= 'z') || (script[end] >= 'A' && script[end] <= 'Z') || (end > i+1 && script[end] >= '0' && script[end] <= '9')) {
				end++
			}
			if end >= len(script) || script[end] != '$' {
				i++
				continue
			}
			tag := script[i : end+1]
			closeAt := strings.Index(script[end+1:], tag)
			if closeAt < 0 {
				i++
				continue
			}
			i = end + 1 + closeAt + len(tag)
			blank(start, i)
		default:
			i++
		}
	}
	return string(out)
}

func analyzeAlterTableActions(path, table string, actionTokens []string) []Finding {
	actions := splitTopLevelCommas(actionTokens)
	var findings []Finding
	for _, action := range actions {
		if len(action) == 0 {
			continue
		}
		upper := make([]string, len(action))
		for i, tok := range action {
			upper[i] = strings.ToUpper(tok)
		}

		switch upper[0] {
		case "DROP":
			// DROP [COLUMN] [IF EXISTS] <col> (exclude DROP CONSTRAINT / DROP DEFAULT / DROP NOT NULL)
			if len(upper) >= 2 && (upper[1] == "CONSTRAINT" || upper[1] == "DEFAULT" || upper[1] == "IDENTITY") {
				continue
			}
			findings = append(findings, Finding{
				Category:   "sql_migration",
				Rule:       "sql_unsafe_drop_column",
				Code:       DiagnosticSQLMigration,
				Severity:   "error",
				Subject:    path,
				Message:    fmt.Sprintf("%s drops a column on table %q; running baseline pods may still read or write it", path, table),
				Suggestion: "Remove all code references to the column first, deploy, and drop the column in a follow-up migration.",
			})

		case "RENAME":
			findings = append(findings, Finding{
				Category:   "sql_migration",
				Rule:       "sql_unsafe_rename",
				Code:       DiagnosticSQLMigration,
				Severity:   "error",
				Subject:    path,
				Message:    fmt.Sprintf("%s renames table or column on %q; running baseline pods referencing the previous name will fail", path, table),
				Suggestion: "Use expand-and-contract: add the new column/table, dual-write and backfill, switch reads, then drop the old name.",
			})

		case "ALTER":
			if containsSequence(upper, "TYPE") {
				findings = append(findings, Finding{
					Category:   "sql_migration",
					Rule:       "sql_unsafe_column_type_change",
					Code:       DiagnosticSQLMigration,
					Severity:   "error",
					Subject:    path,
					Message:    fmt.Sprintf("%s alters column type on table %q; this rewrites the table under ACCESS EXCLUSIVE lock and breaks baseline pods", path, table),
					Suggestion: "Add a new column with the target type, backfill, switch code, then retire the old column.",
				})
			}
			if containsSequence(upper, "SET", "NOT", "NULL") {
				findings = append(findings, Finding{
					Category:   "sql_migration",
					Rule:       "sql_unsafe_set_not_null",
					Code:       DiagnosticSQLMigration,
					Severity:   "error",
					Subject:    path,
					Message:    fmt.Sprintf("%s runs SET NOT NULL on table %q; baseline pods inserting NULL values will fail and PostgreSQL scans under ACCESS EXCLUSIVE lock", path, table),
					Suggestion: "Add a CHECK (... IS NOT NULL) NOT VALID constraint, validate it once all writers populate the column, then set NOT NULL.",
				})
			}

		case "ADD":
			if len(upper) >= 2 && (upper[1] == "CONSTRAINT" || upper[1] == "CHECK" || upper[1] == "FOREIGN" || upper[1] == "UNIQUE" || upper[1] == "PRIMARY") {
				if (containsToken(upper, "CHECK") || containsToken(upper, "FOREIGN")) && !containsSequence(upper, "NOT", "VALID") {
					findings = append(findings, Finding{
						Category:   "sql_migration",
						Rule:       "sql_constraint_lock_risk",
						Code:       DiagnosticSQLMigration,
						Severity:   "warning",
						Subject:    path,
						Message:    fmt.Sprintf("%s adds a CHECK or FOREIGN KEY constraint on existing table %q without NOT VALID; PostgreSQL validates the whole table under lock", path, table),
						Suggestion: "Add the constraint with NOT VALID and run VALIDATE CONSTRAINT in a separate step.",
					})
				}
				continue
			}
			// ADD [COLUMN] <name> <type> ... NOT NULL without DEFAULT / GENERATED
			if containsSequence(upper, "NOT", "NULL") && !containsToken(upper, "DEFAULT") && !containsToken(upper, "GENERATED") {
				findings = append(findings, Finding{
					Category:   "sql_migration",
					Rule:       "sql_unsafe_add_not_null_column",
					Code:       DiagnosticSQLMigration,
					Severity:   "error",
					Subject:    path,
					Message:    fmt.Sprintf("%s adds a NOT NULL column without DEFAULT on table %q; existing rows fail and baseline pods omitting the column cannot insert", path, table),
					Suggestion: "Add the column as nullable or with a DEFAULT value, deploy writers, backfill, then enforce NOT NULL.",
				})
			}
		}
	}
	return findings
}

func tokenizeSQL(s string) []string {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch ch {
		case ' ', '\t', '\n', '\r':
			flush()
		case '(', ')', ',':
			flush()
			tokens = append(tokens, string(ch))
		default:
			cur.WriteByte(ch)
		}
	}
	flush()
	return tokens
}

func splitTopLevelCommas(tokens []string) [][]string {
	var parts [][]string
	var cur []string
	depth := 0
	for _, tok := range tokens {
		switch tok {
		case "(":
			depth++
			cur = append(cur, tok)
		case ")":
			if depth > 0 {
				depth--
			}
			cur = append(cur, tok)
		case ",":
			if depth == 0 {
				parts = append(parts, cur)
				cur = nil
				continue
			}
			cur = append(cur, tok)
		default:
			cur = append(cur, tok)
		}
	}
	if len(cur) > 0 {
		parts = append(parts, cur)
	}
	return parts
}

func parseCreateTableTarget(tokens []string) (string, bool) {
	i := 1
	for i < len(tokens) {
		u := strings.ToUpper(tokens[i])
		if u == "TEMP" || u == "TEMPORARY" || u == "UNLOGGED" {
			i++
			continue
		}
		break
	}
	if i >= len(tokens) || strings.ToUpper(tokens[i]) != "TABLE" {
		return "", false
	}
	i++
	if i+2 < len(tokens) && strings.ToUpper(tokens[i]) == "IF" && strings.ToUpper(tokens[i+1]) == "NOT" && strings.ToUpper(tokens[i+2]) == "EXISTS" {
		i += 3
	}
	if i >= len(tokens) {
		return "", false
	}
	return normalizeSQLTableName(tokens[i]), true
}

func parseCreateIndexTarget(tokens []string) (string, bool, bool) {
	i := 1
	if i < len(tokens) && strings.ToUpper(tokens[i]) == "UNIQUE" {
		i++
	}
	if i >= len(tokens) || strings.ToUpper(tokens[i]) != "INDEX" {
		return "", false, false
	}
	i++
	concurrent := false
	if i < len(tokens) && strings.ToUpper(tokens[i]) == "CONCURRENTLY" {
		concurrent = true
		i++
	}
	for i < len(tokens) {
		if strings.ToUpper(tokens[i]) == "ON" {
			i++
			if i < len(tokens) && strings.ToUpper(tokens[i]) == "ONLY" {
				i++
			}
			if i < len(tokens) {
				return normalizeSQLTableName(tokens[i]), concurrent, true
			}
			return "", concurrent, false
		}
		i++
	}
	return "", concurrent, false
}

func parseAlterTableTarget(tokens []string) (string, int) {
	i := 2
	if i+1 < len(tokens) && strings.ToUpper(tokens[i]) == "IF" && strings.ToUpper(tokens[i+1]) == "EXISTS" {
		i += 2
	}
	if i < len(tokens) && strings.ToUpper(tokens[i]) == "ONLY" {
		i++
	}
	if i >= len(tokens) {
		return "", len(tokens)
	}
	return normalizeSQLTableName(tokens[i]), i + 1
}

func normalizeSQLTableName(raw string) string {
	cleaned := strings.TrimSpace(strings.ReplaceAll(raw, `"`, ""))
	cleaned = strings.ToLower(cleaned)
	if idx := strings.LastIndex(cleaned, "."); idx >= 0 {
		return cleaned[idx+1:]
	}
	return cleaned
}

func containsToken(tokens []string, needle string) bool {
	for _, t := range tokens {
		if t == needle {
			return true
		}
	}
	return false
}

func containsSequence(tokens []string, seq ...string) bool {
	if len(seq) == 0 || len(tokens) < len(seq) {
		return false
	}
	for i := 0; i <= len(tokens)-len(seq); i++ {
		match := true
		for j := range seq {
			if tokens[i+j] != seq[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}
