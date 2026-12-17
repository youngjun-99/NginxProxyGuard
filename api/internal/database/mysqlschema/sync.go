package mysqlschema

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"

	"nginx-proxy-guard/internal/database/dialect"
)

// SyncReport says what Sync did.
type SyncReport struct {
	Executed []string    // DDL that ran
	Failed   []SyncError // DDL the server refused
	Drift    []string    // differences Sync does not repair (it never retypes or drops)
	Created  []string    // tables created by this run
}

// SyncError is one refused statement.
type SyncError struct {
	Statement string
	Err       error
}

func (e SyncError) Error() string {
	return fmt.Sprintf("%v (statement: %s)", e.Err, oneLine(truncate(e.Statement)))
}

// Err folds the failures into one error, or nil.
func (r *SyncReport) Err() error {
	if len(r.Failed) == 0 {
		return nil
	}
	errs := make([]error, len(r.Failed))
	for i, f := range r.Failed {
		errs[i] = f
	}
	return errors.Join(errs...)
}

// liveSchema is what information_schema says the connected database has.
type liveSchema struct {
	tables      map[string]bool
	views       map[string]bool
	columns     map[string]map[string]string // table -> column -> COLUMN_TYPE
	defaults    map[string]map[string]liveDefault
	viewColumns map[string][]string
	indexes     map[string]map[string]bool // table -> index name
	constraints map[string]bool            // FK and CHECK names, schema-wide
}

// Sync brings the connected MySQL database up to the model.
//
// It adds missing tables (whole, with their keys and checks), missing
// columns, indexes, checks and foreign keys, and views whose column list
// changed. It changes an existing column in two cases only: its default,
// where an upgrade-list ALTER COLUMN SET/DROP DEFAULT decided it (those run
// on every PostgreSQL boot, so existing installs take the new default there
// too), and a TEXT column the schema holds in MEDIUMTEXT, which it widens
// (arrays were held in TEXT before). It never drops, narrows or otherwise
// rewrites an existing object — a schema change that needs that is a
// migration of its own — and reports such differences as drift. Every statement runs on its own, so one
// the server refuses does not stop the rest; the refusals are in the report.
// Running it again changes nothing.
func (s *Schema) Sync(ctx context.Context, db *sql.DB) (*SyncReport, error) {
	live, err := readLive(ctx, db)
	if err != nil {
		return nil, err
	}
	report := &SyncReport{}
	exec := func(stmt string) bool {
		if _, err := db.ExecContext(ctx, dialect.Raw(stmt)); err != nil {
			report.Failed = append(report.Failed, SyncError{Statement: stmt, Err: err})
			return false
		}
		report.Executed = append(report.Executed, stmt)
		return true
	}

	for _, name := range sortedKeys(s.plans) {
		p := s.plans[name]
		if !live.tables[name] {
			if exec(p.createTableSQL()) {
				report.Created = append(report.Created, name)
			}
			continue
		}

		cols := live.columns[name]
		for i, c := range p.columns {
			if have, ok := cols[c.name]; ok {
				want := strings.ToLower(columnTypeOf(c.sql))
				switch {
				case sameType(have, want):
				case have == "text" && want == "mediumtext" &&
					live.defaults[name][c.name].nullable != strings.Contains(c.sql, " NOT NULL"):
					// Widening keeps every value. MODIFY restates the whole
					// column, so only while its nullability is the schema's.
					if exec(fmt.Sprintf("ALTER TABLE %s MODIFY COLUMN %s", quoteIdent(name), c.sql)) {
						cols[c.name] = want
					}
				default:
					report.Drift = append(report.Drift, fmt.Sprintf("%s.%s is %s, the schema says %s", name, c.name, have, want))
				}
				continue
			}
			stmt := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s", quoteIdent(name), c.sql)
			if i > 0 {
				stmt += " AFTER " + quoteIdent(p.columns[i-1].name)
			}
			exec(stmt)
		}
		var createDefaults map[string]string
		for _, d := range p.defaults {
			have, ok := live.defaults[name][d.column]
			if !ok {
				continue // just added, with the default it should have
			}
			if have.generated && !have.value.Valid {
				// MySQL before 8.0.2x reports every TEXT expression default
				// as NULL in information_schema; SHOW CREATE TABLE has it.
				if createDefaults == nil {
					if createDefaults, err = readCreateTableDefaults(ctx, db, name); err != nil {
						return nil, err
					}
				}
				have.expression = createDefaults[d.column]
			}
			same, known := have.matches(d.want)
			switch {
			case same:
			case !known:
				report.Drift = append(report.Drift, fmt.Sprintf("%s.%s: cannot compare the default this server reports with the schema's %s", name, d.column, orNone(d.want)))
			case !d.expr && d.want == "":
				exec(fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s DROP DEFAULT", quoteIdent(name), quoteIdent(d.column)))
			case !d.expr:
				exec(fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET DEFAULT %s", quoteIdent(name), quoteIdent(d.column), d.want))
			case sameType(cols[d.column], strings.ToLower(columnTypeOf(d.def))) && have.nullable != strings.Contains(d.def, " NOT NULL"):
				// MODIFY restates the whole column; it is only safe while the
				// type and nullability it states are the ones the column has.
				exec(fmt.Sprintf("ALTER TABLE %s MODIFY COLUMN %s", quoteIdent(name), d.def))
			default:
				report.Drift = append(report.Drift, fmt.Sprintf("%s.%s: the default should be %s, but the column's type or nullability differs from the schema", name, d.column, orNone(d.want)))
			}
		}
		for _, k := range p.keys {
			if k.name == "" { // primary key
				if !live.indexes[name]["PRIMARY"] {
					report.Drift = append(report.Drift, name+" has no primary key")
				}
				continue
			}
			if !live.indexes[name][k.name] {
				exec(fmt.Sprintf("ALTER TABLE %s ADD %s", quoteIdent(name), k.sql))
			}
		}
		for _, ch := range p.checks {
			if !live.constraints[ch.name] {
				exec(fmt.Sprintf("ALTER TABLE %s ADD %s", quoteIdent(name), ch.sql))
			}
		}
	}

	for _, fk := range s.fks {
		if !live.constraints[fk.name] {
			exec(fk.sql)
		}
	}

	for _, name := range sortedKeys(s.views) {
		v := s.views[name]
		stmt, err := s.viewSQL(v)
		if err != nil || stmt == "" {
			continue
		}
		if live.views[name] && equalStrings(live.viewColumns[name], s.viewColumns(v)) {
			continue
		}
		exec(stmt)
	}

	for _, d := range report.Drift {
		log.Printf("[MySQL schema] drift (not repaired): %s", d)
	}
	return report, nil
}

func readLive(ctx context.Context, db *sql.DB) (*liveSchema, error) {
	live := &liveSchema{
		tables:      map[string]bool{},
		views:       map[string]bool{},
		columns:     map[string]map[string]string{},
		defaults:    map[string]map[string]liveDefault{},
		viewColumns: map[string][]string{},
		indexes:     map[string]map[string]bool{},
		constraints: map[string]bool{},
	}

	rows, err := db.QueryContext(ctx, dialect.Raw(
		"SELECT TABLE_NAME, TABLE_TYPE FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE()"))
	if err != nil {
		return nil, fmt.Errorf("reading tables: %w", err)
	}
	for rows.Next() {
		var name, typ string
		if err := rows.Scan(&name, &typ); err != nil {
			rows.Close()
			return nil, err
		}
		if typ == "VIEW" {
			live.views[strings.ToLower(name)] = true
		} else {
			live.tables[strings.ToLower(name)] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = db.QueryContext(ctx, dialect.Raw(
		"SELECT TABLE_NAME, COLUMN_NAME, COLUMN_TYPE, COLUMN_DEFAULT, EXTRA, IS_NULLABLE FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() ORDER BY TABLE_NAME, ORDINAL_POSITION"))
	if err != nil {
		return nil, fmt.Errorf("reading columns: %w", err)
	}
	for rows.Next() {
		var table, col, typ, extra, nullable string
		var def sql.NullString
		if err := rows.Scan(&table, &col, &typ, &def, &extra, &nullable); err != nil {
			rows.Close()
			return nil, err
		}
		table, col = strings.ToLower(table), strings.ToLower(col)
		if live.views[table] {
			live.viewColumns[table] = append(live.viewColumns[table], col)
			continue
		}
		if live.columns[table] == nil {
			live.columns[table] = map[string]string{}
			live.defaults[table] = map[string]liveDefault{}
		}
		live.columns[table][col] = strings.ToLower(typ)
		live.defaults[table][col] = liveDefault{
			value:     def,
			generated: strings.Contains(strings.ToUpper(extra), "DEFAULT_GENERATED"),
			nullable:  nullable == "YES",
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = db.QueryContext(ctx, dialect.Raw(
		"SELECT DISTINCT TABLE_NAME, INDEX_NAME FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = DATABASE()"))
	if err != nil {
		return nil, fmt.Errorf("reading indexes: %w", err)
	}
	for rows.Next() {
		var table, idx string
		if err := rows.Scan(&table, &idx); err != nil {
			rows.Close()
			return nil, err
		}
		table = strings.ToLower(table)
		if live.indexes[table] == nil {
			live.indexes[table] = map[string]bool{}
		}
		if idx != "PRIMARY" {
			idx = strings.ToLower(idx)
		}
		live.indexes[table][idx] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = db.QueryContext(ctx, dialect.Raw(
		"SELECT CONSTRAINT_NAME FROM information_schema.TABLE_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = DATABASE() AND CONSTRAINT_TYPE IN ('FOREIGN KEY', 'CHECK')"))
	if err != nil {
		return nil, fmt.Errorf("reading constraints: %w", err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, err
		}
		live.constraints[strings.ToLower(name)] = true
	}
	rows.Close()
	return live, rows.Err()
}

// columnTypeOf extracts the type from a rendered column definition.
func columnTypeOf(def string) string {
	// `name` TYPE ...
	rest := def[strings.Index(def, "` ")+2:]
	if i := strings.IndexByte(rest, ' '); i >= 0 {
		rest = rest[:i]
	}
	return rest
}

// sameType compares information_schema's COLUMN_TYPE with a rendered type.
func sameType(have, want string) bool {
	if have == want {
		return true
	}
	switch want {
	case "boolean":
		return have == "tinyint(1)"
	case "int":
		return have == "int" || have == "int(11)"
	case "bigint":
		return have == "bigint" || have == "bigint(20)"
	case "smallint":
		return have == "smallint" || have == "smallint(6)"
	case "mediumtext":
		return have == "longtext" // wider still
	}
	return false
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// liveDefault is a column default as information_schema.COLUMNS reports it.
type liveDefault struct {
	value     sql.NullString // COLUMN_DEFAULT
	generated bool           // EXTRA has DEFAULT_GENERATED: an expression default
	nullable  bool
	// expression is the default as SHOW CREATE TABLE spells it, without the
	// parentheses, read only where COLUMN_DEFAULT hides it.
	expression string
}

// createTableString is a one-string expression default as SHOW CREATE TABLE
// spells it: _utf8mb4'abc'.
var createTableString = regexp.MustCompile(`^_[A-Za-z0-9]+'(.*)'$`)

// generatedString is how information_schema shows an expression default that
// is one string literal, DEFAULT ('abc'): _utf8mb4\'abc\'.
var generatedString = regexp.MustCompile(`^_[A-Za-z0-9]+\\'(.*)\\'$`)

// read returns the default as a plain value: the literal, the string of a
// one-string expression, or null for none. known is false for what cannot be
// read back: other expressions (UUID(), CURRENT_TIMESTAMP(6)), and the NULL
// that MySQL before 8.0.2x reports for every TEXT expression default.
func (d liveDefault) read() (value string, null, known bool) {
	if !d.value.Valid && d.generated && d.expression != "" {
		m := createTableString.FindStringSubmatch(d.expression)
		if m == nil {
			return "", false, false
		}
		return unescapeMySQL(m[1]), false, true
	}
	if !d.value.Valid {
		return "", true, !d.generated
	}
	if !d.generated {
		return d.value.String, false, true
	}
	m := generatedString.FindStringSubmatch(d.value.String)
	if m == nil {
		return "", false, false
	}
	// Two levels of escaping: information_schema's, over the stored
	// expression's own string literal.
	return unescapeMySQL(unescapeMySQL(m[1])), false, true
}

// matches reports whether the live default is want, a rendered DEFAULT
// expression ("" for none). known is false when either side is an expression
// Sync cannot compare; it then leaves the column alone.
func (d liveDefault) matches(want string) (same, known bool) {
	have, haveNull, ok := d.read()
	if !ok {
		return false, false
	}
	value, wantNull, ok := renderedValue(want)
	if !ok {
		return false, false
	}
	if haveNull || wantNull {
		return haveNull == wantNull, true
	}
	if have == value {
		return true, true
	}
	// DECIMAL reports its scale: 1.5 is shown as 1.50.
	a, errA := strconv.ParseFloat(have, 64)
	b, errB := strconv.ParseFloat(value, 64)
	return errA == nil && errB == nil && a == b, true
}

var renderedNumber = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)

// renderedValue is the value of a DEFAULT expression renderDefault produced,
// in the form information_schema reports it: booleans as 1 and 0, strings
// unquoted. ok is false for any other expression.
func renderedValue(want string) (value string, null, ok bool) {
	switch {
	case want == "", strings.EqualFold(want, "NULL"):
		return "", true, true
	case want == "TRUE":
		return "1", false, true
	case want == "FALSE":
		return "0", false, true
	case renderedNumber.MatchString(want):
		return want, false, true
	}
	lit := want
	if strings.HasPrefix(lit, "(") && strings.HasSuffix(lit, ")") {
		lit = lit[1 : len(lit)-1]
	}
	if len(lit) < 2 || lit[0] != '\'' || lit[len(lit)-1] != '\'' {
		return "", false, false
	}
	inner := lit[1 : len(lit)-1]
	if strings.Contains(strings.ReplaceAll(inner, "''", ""), "'") {
		return "", false, false // more than one literal
	}
	return strings.ReplaceAll(inner, "''", "'"), false, true
}

// unescapeMySQL undoes MySQL's backslash escaping of a string literal's
// contents.
func unescapeMySQL(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			switch s[i] {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			case '0':
				b.WriteByte(0)
			case 'Z':
				b.WriteByte(26)
			default:
				b.WriteByte(s[i])
			}
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// readCreateTableDefaults returns the expression defaults SHOW CREATE TABLE
// states for table, column -> expression without its parentheses.
func readCreateTableDefaults(ctx context.Context, db *sql.DB, table string) (map[string]string, error) {
	var name, create string
	if err := db.QueryRowContext(ctx, dialect.Raw("SHOW CREATE TABLE "+quoteIdent(table))).Scan(&name, &create); err != nil {
		return nil, fmt.Errorf("reading the definition of %s: %w", table, err)
	}
	return createTableDefaults(create), nil
}

// createTableDefaults picks the DEFAULT (expr) clauses out of a SHOW CREATE
// TABLE text, one column per line. The column name is quoted with backticks,
// or with double quotes under ANSI_QUOTES, which NPG's sessions set.
func createTableDefaults(create string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(create, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "`") && !strings.HasPrefix(line, `"`) {
			continue
		}
		end := strings.IndexByte(line[1:], line[0])
		if end < 0 {
			continue
		}
		col := strings.ToLower(line[1 : end+1])
		i := strings.Index(line, " DEFAULT (")
		if i < 0 {
			continue
		}
		if expr, ok := parenthesised(line[i+len(" DEFAULT "):]); ok {
			out[col] = expr
		}
	}
	return out
}

// parenthesised returns what the parenthesis s starts with encloses, reading
// MySQL string literals ('...', with \ escapes and doubled quotes) as opaque.
func parenthesised(s string) (string, bool) {
	depth := 0
	inString := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inString && c == '\\':
			i++
		case inString && c == '\'' && i+1 < len(s) && s[i+1] == '\'':
			i++
		case c == '\'':
			inString = !inString
		case inString:
		case c == '(':
			depth++
		case c == ')':
			depth--
			if depth == 0 {
				return s[1:i], true
			}
		}
	}
	return "", false
}

func orNone(want string) string {
	if want == "" {
		return "no default"
	}
	return want
}
