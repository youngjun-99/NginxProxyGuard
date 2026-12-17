package integration

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	_ "github.com/go-sql-driver/mysql"

	"nginx-proxy-guard/internal/database"
	"nginx-proxy-guard/internal/database/dialect"
	"nginx-proxy-guard/internal/database/dialect/sqlscan"
)

// These tests need a MySQL 8.4 server. NPG_MYSQL_TEST_URL names a database
// they drop and recreate, so point it at a scratch one:
//
//	docker run -d --name npg-mysql-test -e MYSQL_ROOT_PASSWORD=root -p 33071:3306 mysql:8.4
//	NPG_MYSQL_TEST_URL='mysql://root:root@127.0.0.1:33071/npg_it' \
//	    go test ./tests/integration/ -run MySQL -v
func mysqlTestURL(t *testing.T) string {
	t.Helper()
	u := os.Getenv("NPG_MYSQL_TEST_URL")
	if u == "" {
		t.Skip("NPG_MYSQL_TEST_URL is not set; skipping the MySQL integration tests")
	}
	return u
}

// rawMySQL opens a plain go-sql-driver connection with the session settings
// NPG uses, to the database named in rawURL (or none).
func rawMySQL(t *testing.T, rawURL, dbName string) *sql.DB {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + dbName
	dsn, err := dialect.MySQLDSN(u.String(), false)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// freshMySQL recreates the test database and opens it through NPG.
func freshMySQL(t *testing.T) *database.DB {
	t.Helper()
	raw := mysqlTestURL(t)
	u, _ := url.Parse(raw)
	name := strings.TrimPrefix(u.Path, "/")
	admin := rawMySQL(t, raw, "mysql")
	for _, q := range []string{
		"DROP DATABASE IF EXISTS `" + name + "`",
		"CREATE DATABASE `" + name + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin",
	} {
		if _, err := admin.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	db, err := database.New(raw)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if !db.IsMySQL() {
		t.Fatalf("engine detected as %s", db.Kind())
	}
	return db
}

func TestMySQLMigrationsApplyCleanly(t *testing.T) {
	db := freshMySQL(t)
	if err := db.RunMigrations(); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	if n, last := db.MigrationHealth(); n > 0 {
		t.Fatalf("%d migration statement(s) failed; last: %s", n, last)
	}
	// Every boot replays the upgrades; a second run must be just as clean.
	db2, err := database.New(mysqlTestURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	if err := db2.RunMigrations(); err != nil {
		t.Fatalf("second RunMigrations: %v", err)
	}
	if n, last := db2.MigrationHealth(); n > 0 {
		t.Fatalf("re-run: %d migration statement(s) failed; last: %s", n, last)
	}
}

// TestMySQLEveryQueryPrepares has the server PREPARE every statement the
// application contains, as translated. A prepare parses the statement and
// resolves every table, column and function it names without running it, so
// this catches a translation MySQL rejects and a query naming a column the
// MySQL schema lacks.
func TestMySQLEveryQueryPrepares(t *testing.T) {
	db := freshMySQL(t)
	if err := db.RunMigrations(); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	u, _ := url.Parse(mysqlTestURL(t))
	raw := rawMySQL(t, mysqlTestURL(t), strings.TrimPrefix(u.Path, "/"))

	root, _ := filepath.Abs(filepath.Join("..", "..", "internal"))
	lits, err := sqlscan.Literals(root, sqlscan.SkipNonApplication)
	if err != nil {
		t.Fatal(err)
	}
	var failures []string
	prepared := 0
	for _, lit := range lits {
		stmts, err := dialect.PreparableSQL(lit.Text)
		if err != nil {
			if !errors.Is(err, dialect.ErrUntranslatable) {
				failures = append(failures, fmt.Sprintf("%s:%d: translate: %v", lit.File, lit.Line, err))
			}
			continue // untranslatable ones are TestEveryQueryTranslates' business
		}
		for _, q := range stmts {
			st, err := raw.Prepare(q)
			if err != nil {
				failures = append(failures, fmt.Sprintf("%s:%d: %v\n    %s", lit.File, lit.Line, err, oneLine(q)))
				continue
			}
			st.Close()
			prepared++
		}
	}
	sort.Strings(failures)
	if len(failures) > 0 {
		t.Fatalf("%d statement(s) MySQL refuses (%d prepared fine):\n\n%s", len(failures), prepared, strings.Join(failures, "\n"))
	}
	t.Logf("%d statements prepared on MySQL", prepared)
}

// TestMySQLPartialIndexUpsertReturning runs the backup importer's DNS provider
// upsert, whose arbiter is a partial unique index. A row outside the index's
// predicate can never conflict, so PostgreSQL always inserts it; the MySQL
// read-back used to look for it by conflict target AND predicate and found
// nothing ("sql: no rows in result set"), which failed every restore of a
// backup holding a non-default DNS provider.
func TestMySQLPartialIndexUpsertReturning(t *testing.T) {
	db := freshMySQL(t)
	if err := db.RunMigrations(); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	const upsert = `
		INSERT INTO dns_providers (name, provider_type, credentials, is_default)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (is_default) WHERE is_default = true DO UPDATE
		SET name = EXCLUDED.name, provider_type = EXCLUDED.provider_type,
		    credentials = EXCLUDED.credentials, updated_at = NOW()
		RETURNING id
	`
	run := func(name string, isDefault bool) string {
		t.Helper()
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		var id string
		if err := tx.QueryRow(upsert, name, "cloudflare", `{}`, isDefault).Scan(&id); err != nil {
			tx.Rollback()
			t.Fatalf("upsert %s (is_default=%v): %v", name, isDefault, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return id
	}
	nameOf := func(id string) string {
		t.Helper()
		var name string
		if err := db.QueryRow(`SELECT name FROM dns_providers WHERE id = $1`, id).Scan(&name); err != nil {
			t.Fatalf("read back %s: %v", id, err)
		}
		return name
	}

	plain1 := run("plain-1", false)
	plain2 := run("plain-2", false)
	if plain1 == "" || plain1 == plain2 {
		t.Fatalf("non-default inserts returned ids %q and %q", plain1, plain2)
	}
	if got := nameOf(plain2); got != "plain-2" {
		t.Fatalf("id %s names %q, want plain-2", plain2, got)
	}

	def := run("default-1", true)
	again := run("default-2", true) // conflicts: updates the default row in place
	if again != def {
		t.Fatalf("conflicting upsert returned %s, want the existing default row %s", again, def)
	}
	if got := nameOf(def); got != "default-2" {
		t.Fatalf("default row names %q after the conflicting upsert, want default-2", got)
	}

	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM dns_providers`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("%d dns_providers rows, want 3", n)
	}
}

// TestMySQLUpgradeCarriesInstallsForward boots a database shaped like a
// MySQL install of v2.70, the release before the upgrades below, and checks
// that each reaches it as it reaches a PostgreSQL install: the DO-block data
// upgrades (MySQL forms in database.mysqlDataUpgrades) and the defaults the
// upgrade list changed. A later boot must keep what the operator did since.
func TestMySQLUpgradeCarriesInstallsForward(t *testing.T) {
	db := freshMySQL(t)
	if err := db.RunMigrations(); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	u, _ := url.Parse(mysqlTestURL(t))
	raw := rawMySQL(t, mysqlTestURL(t), strings.TrimPrefix(u.Path, "/"))
	exec := func(q string) {
		t.Helper()
		if _, err := raw.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	const host1, host2 = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"

	// What v2.70 left: no CRS 941310 exclusion, no use_global, the old
	// global_settings defaults, and Global Settings never saved.
	for _, q := range []string{
		"DELETE FROM `global_waf_rule_exclusions` WHERE `rule_id` = '941310'",
		"DELETE FROM `schema_migrations` WHERE `version` = 'crs_941310_default_off_v1'",
		"ALTER TABLE `fail2ban_configs` DROP COLUMN `use_global`",
		"ALTER TABLE `fail2ban_configs` ALTER COLUMN `fail_codes` SET DEFAULT '401,403,404'",
		"DELETE FROM `global_settings`",
		"ALTER TABLE `global_settings` ALTER COLUMN `access_log_enabled` SET DEFAULT TRUE, ALTER COLUMN `keepalive_timeout` SET DEFAULT 30, ALTER COLUMN `brotli_enabled` SET DEFAULT FALSE",
		"INSERT INTO `proxy_hosts` (`id`, `domain_names`, `forward_scheme`, `forward_host`, `forward_port`) VALUES ('" + host1 + "', '{\"a.example\"}', 'http', 'a', 80), ('" + host2 + "', '{\"b.example\"}', 'http', 'b', 80)",
		// Host 1 at the starting values, host 2 set to its own.
		"INSERT INTO `fail2ban_configs` (`proxy_host_id`, `max_retries`, `find_time`, `ban_time`) VALUES ('" + host1 + "', 5, 600, 3600), ('" + host2 + "', 3, 600, 3600)",
	} {
		exec(q)
	}

	boot := func() {
		t.Helper()
		next, err := database.New(mysqlTestURL(t))
		if err != nil {
			t.Fatal(err)
		}
		defer next.Close()
		if err := next.RunMigrations(); err != nil {
			t.Fatalf("RunMigrations: %v", err)
		}
		if n, last := next.MigrationHealth(); n > 0 {
			t.Fatalf("%d migration statement(s) failed; last: %s", n, last)
		}
	}
	count := func(q string) int {
		t.Helper()
		var n int
		if err := raw.QueryRow(q).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	str := func(q string) string {
		t.Helper()
		var s sql.NullString
		if err := raw.QueryRow(q).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s.String
	}
	columnDefault := func(table, col string) string {
		return str("SELECT COLUMN_DEFAULT FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = '" + table + "' AND COLUMN_NAME = '" + col + "'")
	}

	boot()

	// Through NPG's own sessions (ANSI_QUOTES, NO_BACKSLASH_ESCAPES), the
	// schema now reads as current: nothing to apply, no drift.
	schema, err := database.MySQLSchema()
	if err != nil {
		t.Fatal(err)
	}
	report, err := schema.Sync(context.Background(), db.DB)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Executed) > 0 || len(report.Failed) > 0 || len(report.Drift) > 0 {
		t.Errorf("Sync after the upgrade was not a no-op:\nexecuted: %v\nfailed: %v\ndrift: %v", report.Executed, report.Failed, report.Drift)
	}

	if n := count("SELECT COUNT(*) FROM `global_waf_rule_exclusions` WHERE `rule_id` = '941310' AND `disabled_by` = 'system'"); n != 1 {
		t.Errorf("CRS 941310 exclusions: %d, want 1", n)
	}
	if n := count("SELECT COUNT(*) FROM `schema_migrations` WHERE `version` = 'crs_941310_default_off_v1'"); n != 1 {
		t.Errorf("crs_941310_default_off_v1 marker: %d, want 1", n)
	}
	if n := count("SELECT COUNT(*) FROM `fail2ban_configs` WHERE `proxy_host_id` = '" + host1 + "' AND `use_global`"); n != 1 {
		t.Error("the host at the starting values does not follow the global Fail2ban settings")
	}
	if n := count("SELECT COUNT(*) FROM `fail2ban_configs` WHERE `proxy_host_id` = '" + host2 + "' AND NOT `use_global`"); n != 1 {
		t.Error("the host with its own values was switched to the global Fail2ban settings")
	}
	// The built-in values, access log copy on, written down before the
	// default changed.
	if got := str("SELECT CONCAT(`access_log_enabled`, ' ', `keepalive_timeout`, ' ', `brotli_enabled`, ' ', `large_client_header_buffers`) FROM `global_settings`"); got != "1 65 1 4 8k" {
		t.Errorf("global_settings row = %q, want the built-in values with access_log_enabled 1: \"1 65 1 4 8k\"", got)
	}
	for _, c := range []struct{ table, col, want string }{
		{"global_settings", "access_log_enabled", "0"},
		{"global_settings", "keepalive_timeout", "65"},
		{"global_settings", "brotli_enabled", "1"},
		{"fail2ban_configs", "fail_codes", "403"},
	} {
		if got := columnDefault(c.table, c.col); got != c.want {
			t.Errorf("%s.%s default = %q, want %q", c.table, c.col, got, c.want)
		}
	}

	// What the operator does next stays: 941310 back on, host 2 back on its
	// own values, Global Settings saved with the copy off.
	exec("DELETE FROM `global_waf_rule_exclusions` WHERE `rule_id` = '941310'")
	exec("UPDATE `fail2ban_configs` SET `use_global` = FALSE")
	exec("UPDATE `global_settings` SET `access_log_enabled` = FALSE")
	boot()
	if n := count("SELECT COUNT(*) FROM `global_waf_rule_exclusions` WHERE `rule_id` = '941310'"); n != 0 {
		t.Error("a later boot turned CRS 941310 off again")
	}
	if n := count("SELECT COUNT(*) FROM `fail2ban_configs` WHERE `use_global`"); n != 0 {
		t.Error("a later boot switched hosts to the global Fail2ban settings again")
	}
	if got := str("SELECT CONCAT(COUNT(*), ' ', MAX(`access_log_enabled`)) FROM `global_settings`"); got != "1 0" {
		t.Errorf("global_settings after a later boot = %q, want one row with the copy off", got)
	}
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		return s[:300] + "..."
	}
	return s
}
