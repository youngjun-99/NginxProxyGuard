package mysqlschema

import (
	"database/sql"
	"testing"
)

// The live values are what information_schema.COLUMNS reported on MySQL 8.4,
// 8.0.46 and 8.0.17 for the defaults Sync renders.
func TestLiveDefaultMatches(t *testing.T) {
	str := func(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }
	for _, tc := range []struct {
		name      string
		live      liveDefault
		want      string
		same, cmp bool
	}{
		{"int", liveDefault{value: str("65")}, "65", true, true},
		{"int changed", liveDefault{value: str("30")}, "65", false, true},
		{"negative", liveDefault{value: str("-1")}, "-1", true, true},
		{"decimal scale", liveDefault{value: str("1.50")}, "1.5", true, true},
		{"bool true", liveDefault{value: str("1")}, "TRUE", true, true},
		{"bool changed", liveDefault{value: str("1")}, "FALSE", false, true},
		{"varchar", liveDefault{value: str("4 8k")}, "'4 8k'", true, true},
		{"varchar quote", liveDefault{value: str("it's")}, "'it''s'", true, true},
		{"varchar number", liveDefault{value: str("403")}, "'403'", true, true},
		{"varchar changed", liveDefault{value: str("401,403,404")}, "'403'", false, true},
		{"text expression", liveDefault{value: str(`_utf8mb4\'ECDHE:abc\'`), generated: true}, "('ECDHE:abc')", true, true},
		{"text expression changed", liveDefault{value: str(`_utf8mb4\'ECDHE:abc\'`), generated: true}, "('ECDHE:new')", false, true},
		{"text expression quote", liveDefault{value: str(`_latin1\'a\\\'b\'`), generated: true}, "('a''b')", true, true},
		{"json expression", liveDefault{value: str(`_utf8mb4\'{"a": "b"}\'`), generated: true}, `('{"a": "b"}')`, true, true},
		{"no default", liveDefault{nullable: true}, "", true, true},
		{"default null", liveDefault{nullable: true}, "NULL", true, true},
		{"dropped default", liveDefault{value: str("x")}, "", false, true},
		{"added default", liveDefault{}, "'x'", false, true},
		// What Sync cannot compare, it leaves alone.
		{"uuid", liveDefault{value: str("uuid()"), generated: true}, "(UUID())", false, false},
		{"timestamp", liveDefault{value: str("CURRENT_TIMESTAMP(6)"), generated: true}, "CURRENT_TIMESTAMP(6)", false, false},
		{"concat", liveDefault{value: str(`concat(_utf8mb4\'x\',char(92),_utf8mb4\'y\')`), generated: true}, "(CONCAT('x', CHAR(92 USING utf8mb4), 'y'))", false, false},
		{"8.0.17 text expression", liveDefault{generated: true}, "('ECDHE:abc')", false, false},
		// ... which SHOW CREATE TABLE fills in.
		{"8.0.17 text expression read back", liveDefault{generated: true, expression: `_utf8mb4'ECDHE:abc'`}, "('ECDHE:abc')", true, true},
		{"8.0.17 text expression quote", liveDefault{generated: true, expression: `_utf8mb4'a\'b'`}, "('a''b')", true, true},
		{"8.0.17 text expression changed", liveDefault{generated: true, expression: `_utf8mb4'old'`}, "('new')", false, true},
		{"8.0.17 concat", liveDefault{generated: true, expression: `concat(_utf8mb4'x',char(92),_utf8mb4'y')`}, "('x')", false, false},
	} {
		same, cmp := tc.live.matches(tc.want)
		if same != tc.same || cmp != tc.cmp {
			t.Errorf("%s: matches(%q) = %v, %v; want %v, %v", tc.name, tc.want, same, cmp, tc.same, tc.cmp)
		}
	}
}

// Only defaults an upgrade-list statement decided are kept in step: on
// PostgreSQL a default in 001_init.sql reaches new installs alone.
func TestUpgradeDefaults(t *testing.T) {
	s, err := Build(`CREATE TABLE public.t (
    a integer DEFAULT 1,
    b text DEFAULT 'x'::text,
    c boolean DEFAULT true NOT NULL,
    d integer DEFAULT 4
);
ALTER TABLE public.t ALTER COLUMN d SET DEFAULT 5;`,
		[]Upgrade{
			{Desc: "a", SQL: `ALTER TABLE public.t ALTER COLUMN a SET DEFAULT 2`},
			{Desc: "b", SQL: `ALTER TABLE public.t ALTER COLUMN b SET DEFAULT 'y'`},
			{Desc: "c", SQL: `DO $$ BEGIN ALTER TABLE public.t ALTER COLUMN c DROP DEFAULT; END $$`},
		}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]upgradeDefault{}
	for _, d := range s.plans["t"].defaults {
		got[d.column] = d
	}
	if len(got) != 3 {
		t.Fatalf("defaults kept in step: %v; want a, b and c", s.UpgradeDefaults())
	}
	if d := got["a"]; d.want != "2" || d.expr {
		t.Errorf("a: %+v", d)
	}
	if d := got["b"]; d.want != "('y')" || !d.expr || d.def != "`b` TEXT DEFAULT ('y')" {
		t.Errorf("b: %+v", d)
	}
	if d := got["c"]; d.want != "" {
		t.Errorf("c: %+v", d)
	}
}

// A DO block's data statements are kept, as PostgreSQL text without schema
// qualifiers, for the MySQL runner to apply under its own guard.
func TestBlockData(t *testing.T) {
	s, err := Build(`CREATE TABLE public.t (a integer, b text);`,
		[]Upgrade{{Desc: "seed once", SQL: `DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM schema_migrations WHERE version = 'seed_v1') THEN
        RETURN;
    END IF;
    INSERT INTO public.t (a, b) VALUES (1, 'it''s')
    ON CONFLICT DO NOTHING;
    UPDATE public.t SET b = 'x' WHERE a = 1;
END $$`}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := s.BlockData("seed once")
	want := []string{
		`INSERT INTO t(a, b) VALUES(1, 'it''s') ON CONFLICT DO NOTHING`,
		`UPDATE t SET b = 'x' WHERE a = 1`,
	}
	if len(got) != len(want) {
		t.Fatalf("BlockData = %+v", got)
	}
	for i := range want {
		if got[i].SQL != want[i] || got[i].Source != "seed once" {
			t.Errorf("statement %d = %+v; want %q", i, got[i], want[i])
		}
	}
	if len(s.UpgradeData()) != 0 {
		t.Errorf("block statements must not run with the upgrade data: %+v", s.UpgradeData())
	}
}

// SHOW CREATE TABLE on MySQL 8.0.17, where information_schema reports these
// defaults as NULL.
func TestCreateTableDefaults(t *testing.T) {
	got := createTableDefaults("CREATE TABLE `t` (\n" +
		"  `id` char(36) COLLATE utf8mb4_bin NOT NULL DEFAULT (uuid()),\n" +
		// ANSI_QUOTES, as NPG's sessions run.
		"  \"ansi\" text COLLATE utf8mb4_bin DEFAULT (_utf8mb4'x'),\n" +
		"  `tx` text COLLATE utf8mb4_bin NOT NULL DEFAULT (_utf8mb4'ECDHE:new'),\n" +
		"  `tq` text COLLATE utf8mb4_bin DEFAULT (_utf8mb4'a\\'b) ('),\n" +
		"  `tb` text COLLATE utf8mb4_bin DEFAULT (concat(_utf8mb4'x',char(92),_utf8mb4'y')),\n" +
		"  `i` int NOT NULL DEFAULT '65',\n" +
		"  PRIMARY KEY (`id`)\n" +
		") ENGINE=InnoDB")
	want := map[string]string{
		"id":   "uuid()",
		"ansi": "_utf8mb4'x'",
		"tx":   "_utf8mb4'ECDHE:new'",
		"tq":   `_utf8mb4'a\'b) ('`,
		"tb":   "concat(_utf8mb4'x',char(92),_utf8mb4'y')",
	}
	if len(got) != len(want) {
		t.Fatalf("createTableDefaults = %q", got)
	}
	for col, expr := range want {
		if got[col] != expr {
			t.Errorf("%s: %q, want %q", col, got[col], expr)
		}
	}
}
