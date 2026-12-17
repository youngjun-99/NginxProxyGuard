package integration

import (
	"context"
	"testing"
	"time"

	"nginx-proxy-guard/internal/model"
	"nginx-proxy-guard/internal/repository"
)

// TestMySQLRepositoriesRun calls, on a migrated MySQL database, repository
// methods whose SQL is assembled at run time — filters, searches, per-table
// toggles — which TestMySQLEveryQueryPrepares cannot see, since it reads only
// whole-statement literals. Each must run without an error and, where it
// returns rows, find the ones written here.
func TestMySQLRepositoriesRun(t *testing.T) {
	db := freshMySQL(t)
	if err := db.RunMigrations(); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	ctx := context.Background()
	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}

	const hostID = "11111111-1111-1111-1111-111111111111"
	_, err := db.ExecContext(ctx, `INSERT INTO proxy_hosts (id, domain_names, forward_scheme, forward_host, forward_port)
		VALUES ($1, $2, 'http', 'backend', 80)`, hostID, `{"a.example","*.wild.example"}`)
	must("insert proxy host", err)

	// Logs, with a stream session (#392) and a server port (#389).
	logs := repository.NewLogRepository(db)
	now := time.Now().UTC()
	must("CreateBatch", logs.CreateBatch(ctx, []model.CreateLogRequest{
		{LogType: model.LogTypeAccess, Timestamp: now, Host: "a.example", ClientIP: "203.0.113.7", RequestMethod: "GET",
			RequestURI: "/x?y=1", StatusCode: 403, UpstreamAddr: "10.0.0.5:80", UpstreamStatus: "502", ServerPort: 443,
			HTTPUserAgent: "curl/8", GeoCountryCode: "KR", BlockReason: model.BlockReasonWAF, RuleID: 941100,
			BodyBytesSent: 512, RequestTime: 0.01, ProxyHostID: hostID},
		{LogType: model.LogTypeStream, Timestamp: now, Host: "a.example", ClientIP: "203.0.113.8", StatusCode: 200, ServerPort: 5432},
	}))
	start, end := now.Add(-time.Hour), now.Add(time.Hour)
	str := func(s string) *string { return &s }
	logType := model.LogTypeAccess
	ruleID := int64(941100)
	proxyHostID := hostID
	minSize, maxSize := int64(0), int64(1<<40)
	minTime := 0.0
	full := &model.LogFilter{
		LogType: &logType, Host: str("a.example"), ClientIP: str("203.0.113.7"), RuleID: &ruleID,
		ProxyHostID: &proxyHostID, StartTime: &start, EndTime: &end, Search: str("x"),
		Blocked: true, Hosts: []string{"a.example"}, ClientIPs: []string{"203.0.113.7"}, URIs: []string{"/x"},
		UserAgents: []string{"curl"}, UserAgent: str("curl"), URI: str("/x"), Method: str("GET"),
		GeoCountryCode: str("KR"), StatusCodes: []int{403}, MinSize: &minSize, MaxSize: &maxSize,
		MinRequestTime: &minTime, UpstreamAddr: str("10.0.0"), UpstreamStatus: str("50"),
		ExcludeIPs: []string{"198.51.100.1"}, ExcludeUserAgents: []string{"bot"}, ExcludeURIs: []string{"/health"},
		ExcludeHosts: []string{"b.example"}, ExcludeCountries: []string{"US"},
	}
	list, err := logs.List(ctx, full, 1, 20)
	must("List with every filter", err)
	if list.Total < 1 {
		t.Errorf("List with every filter found %d rows, want the access log row", list.Total)
	}
	stats, err := logs.GetStatsWithFilter(ctx, full)
	must("GetStatsWithFilter with every filter", err)
	if stats == nil {
		t.Error("GetStatsWithFilter returned nil")
	}
	_, err = logs.List(ctx, &model.LogFilter{ProxyHostID: str("not-a-uuid")}, 1, 20)
	must("List by a malformed host id", err)
	streamType := model.LogTypeStream
	streams, err := logs.List(ctx, &model.LogFilter{LogType: &streamType}, 1, 20)
	must("List stream sessions", err)
	if streams.Total != 1 {
		t.Errorf("stream sessions: %d, want 1", streams.Total)
	}

	// Wildcard and mixed-case hosts resolve to the host that serves them.
	hosts := repository.NewProxyHostRepository(db)
	for _, d := range []string{"A.Example", "x.wild.example"} {
		h, err := hosts.GetByDomain(ctx, d)
		must("GetByDomain "+d, err)
		if h == nil || h.ID != hostID {
			t.Errorf("GetByDomain(%q) = %v, want %s", d, h, hostID)
		}
	}
	_, err = hosts.ListHostWAFFlags(ctx)
	must("ListHostWAFFlags", err)
	for _, table := range []string{"geo_restrictions", "bot_filters", "rate_limits", "security_headers"} {
		_, err = hosts.ListHostToggles(ctx, table)
		must("ListHostToggles "+table, err)
	}
	_, err = hosts.ListHostCloudProviderSettings(ctx)
	must("ListHostCloudProviderSettings", err)

	// Banned IPs: every type filter, with and without a search.
	_, err = db.ExecContext(ctx, `INSERT INTO banned_ips (ip_address, reason, proxy_host_id, is_permanent) VALUES ('198.51.100.9', 'fail2ban: 5 failures', $1, TRUE)`, hostID)
	must("insert ban", err)
	bans := repository.NewRateLimitRepository(db.DB)
	for _, banType := range []string{"", "manual", "fail2ban", "waf", "auto"} {
		for _, search := range []string{"", "198.51", "50%_off"} {
			_, err = bans.ListBannedIPs(ctx, nil, banType, search, 1, 20)
			must("ListBannedIPs "+banType+" "+search, err)
			_, err = bans.ListGlobalBannedIPs(ctx, banType, search, 1, 20)
			must("ListGlobalBannedIPs "+banType+" "+search, err)
			_, err = bans.ListHostBannedIPs(ctx, banType, search, 1, 20)
			must("ListHostBannedIPs "+banType+" "+search, err)
		}
	}
	found, err := bans.ListHostBannedIPs(ctx, "", "198.51", 1, 20)
	must("ListHostBannedIPs", err)
	if found.Total != 1 {
		t.Errorf("host bans matching 198.51: %d, want 1", found.Total)
	}

	// Redirect hosts: a search with LIKE metacharacters and a backslash.
	_, _, err = repository.NewRedirectHostRepository(db).Search(ctx, 1, 20, `a_b%c\d`)
	must("RedirectHost Search", err)

	// Maintenance pages (#419).
	maint := repository.NewMaintenanceRepository(db.DB)
	on, page := true, "<p>back soon</p>"
	_, err = maint.SetHost(ctx, hostID, &model.UpdateHostMaintenanceRequest{Enabled: &on, HTML: &page})
	must("SetHost", err)
	_, err = maint.SetHost(ctx, hostID, &model.UpdateHostMaintenanceRequest{HTML: &page})
	must("SetHost again", err)
	ids, err := maint.EnabledHostIDs(ctx)
	must("EnabledHostIDs", err)
	if !ids[hostID] {
		t.Error("the host in maintenance is not listed")
	}
	_, err = maint.HostPages(ctx)
	must("HostPages", err)
	_, err = maint.SetPage(ctx, page)
	must("SetPage", err)
	_, err = maint.SetPage(ctx, page+"!")
	must("SetPage again", err)
	_, err = maint.GetPage(ctx)
	must("GetPage", err)
	must("DeletePage", maint.DeletePage(ctx))

	_, _, err = repository.NewNotificationRepository(db).RecentDeliveries(ctx, "00000000-0000-0000-0000-000000000000", 1, 20)
	must("RecentDeliveries", err)
	var roleID string
	must("a role", db.QueryRowContext(ctx, `SELECT id FROM roles ORDER BY name LIMIT 1`).Scan(&roleID))
	_, _, err = repository.NewAuthRepository(db.DB).GetRoleLabel(ctx, roleID)
	must("GetRoleLabel", err)

	// The global Fail2ban jail is a singleton table, without a key: its
	// UPDATE ... RETURNING reads back the table's one row.
	_, err = bans.GetGlobalFail2ban(ctx)
	must("GetGlobalFail2ban", err)
	retries, action := 7, "block"
	g, err := bans.UpdateGlobalFail2ban(ctx, &model.UpdateGlobalFail2banRequest{MaxRetries: &retries, Action: &action})
	must("UpdateGlobalFail2ban", err)
	if g.MaxRetries != 7 || g.Action != "block" {
		t.Errorf("UpdateGlobalFail2ban returned %+v", g)
	}
	must("SetDirectIPAccessAction", repository.NewGlobalSettingsRepository(db.DB).SetDirectIPAccessAction(ctx, "drop"))

	// A backup taken on MySQL restores on MySQL.
	backups := repository.NewBackupRepository(db.DB)
	data, err := backups.ExportAllData(ctx)
	must("ExportAllData", err)
	_, err = backups.ImportAllData(ctx, data)
	must("ImportAllData", err)
	again, err := backups.ExportAllData(ctx)
	must("ExportAllData after the restore", err)
	if len(again.ProxyHosts) != len(data.ProxyHosts) {
		t.Errorf("proxy hosts after the restore: %d, want %d", len(again.ProxyHosts), len(data.ProxyHosts))
	}
}
