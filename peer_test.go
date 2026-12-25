package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func seedTestDB(t *testing.T, now time.Time) string {
	t.Helper()
	dbFile := filepath.Join(t.TempDir(), "traffic.db")
	db, err := openDB(dbFile)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	hour := now.Format(hourLayout)
	for _, stmt := range []string{
		`INSERT INTO traffic VALUES (?, 'DIRECT', 'a.com', 'curl', 100, 200, 2)`,
		`INSERT INTO traffic VALUES (?, 'Node 1', 'b.com', 'unknown', 10, 90, 1)`,
		`INSERT INTO traffic VALUES (?, 'REJECT-DROP', 'ads.com', 'browser', 5, 5, 1)`,
	} {
		if _, err := db.Exec(stmt, hour); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO meta (key, value) VALUES ('last_ok_at', ?)`, now.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	return dbFile
}

func TestPeerServerAuthAndEndpoints(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 15, 0, 0, time.Local)
	dbFile := seedTestDB(t, now)
	roDB, err := openReadOnlyDB(dbFile)
	if err != nil {
		t.Fatal(err)
	}
	defer roDB.Close()

	if _, err := newPeerServer("127.0.0.1:0", roDB, ""); err == nil {
		t.Fatal("expected newPeerServer to reject empty token")
	}

	srv := httptest.NewServer(newPeerHandler(roDB, "secret-token", func() time.Time { return now }))
	defer srv.Close()

	// Missing and wrong tokens return 401.
	for _, hdr := range []string{"", "Bearer wrong", "Basic secret-token"} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/snapshot", nil)
		if hdr != "" {
			req.Header.Set("Authorization", hdr)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("auth %q -> status %d, want 401", hdr, resp.StatusCode)
		}
	}

	client := newPeerClient()
	peer := peerConfig{Name: "win-pc", URL: srv.URL, Token: "secret-token"}

	// GET /snapshot
	snap, err := client.fetchSnapshot(context.Background(), peer)
	if err != nil {
		t.Fatalf("fetchSnapshot: %v", err)
	}
	if snap.Today.Direct != 300 || snap.Today.Proxy != 100 || snap.Today.Up+snap.Today.Down != 410 {
		t.Errorf("snapshot totals = %+v, want direct=300 proxy=100 total=410 (REJECT excluded from proxy/direct)", snap.Today)
	}
	if snap.Today.Series[10].Direct != 300 || snap.Today.Series[10].Proxy != 100 {
		t.Errorf("hour 10 series = %+v", snap.Today.Series[10])
	}

	// GET /detail
	d, err := client.fetchDetail(context.Background(), peer, "today", "policy", "Node 1")
	if err != nil {
		t.Fatalf("fetchDetail: %v", err)
	}
	if d.Up != 10 || d.Down != 90 || d.Requests != 1 {
		t.Errorf("detail = %+v, want 10/90/1", d)
	}
	if len(d.Breakdowns) != 2 || d.Breakdowns[0].Group != "host" || d.Breakdowns[1].Group != "process" {
		t.Fatalf("breakdowns = %+v", d.Breakdowns)
	}

	// Invalid /detail parameters return 400 and surface error message.
	if _, err := client.fetchDetail(context.Background(), peer, "bad", "policy", "Node 1"); err == nil || !strings.Contains(err.Error(), "unknown period") {
		t.Errorf("bad period err = %v", err)
	}
	if _, err := client.fetchDetail(context.Background(), peer, "today", "bogus", "Node 1"); err == nil || !strings.Contains(err.Error(), "unknown group") {
		t.Errorf("bad group err = %v", err)
	}

	// POST /sql valid query
	rows, err := client.fetchSQL(context.Background(), peer, `SELECT host, up + down AS bytes FROM traffic ORDER BY bytes DESC`)
	if err != nil {
		t.Fatalf("fetchSQL: %v", err)
	}
	if len(rows) != 3 || rows[0]["host"] != "a.com" {
		t.Fatalf("sql rows = %+v", rows)
	}

	// POST /sql rejects write and sandbox-escape attempts with 400.
	for _, badSQL := range []string{
		`DELETE FROM traffic`,
		`PRAGMA query_only = 0`,
		`ATTACH DATABASE ':memory:' AS ext`,
		`VACUUM INTO '` + filepath.ToSlash(filepath.Join(t.TempDir(), "out.db")) + `'`,
	} {
		if _, err := client.fetchSQL(context.Background(), peer, badSQL); err == nil {
			t.Errorf("expected POST /sql to reject %q", badSQL)
		}
	}
}

func TestSQLCommandLocalAndRemoteAndErrors(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 15, 0, 0, time.Local)
	dbFile := seedTestDB(t, now)
	roDB, err := openReadOnlyDB(dbFile)
	if err != nil {
		t.Fatal(err)
	}
	defer roDB.Close()

	srv := httptest.NewServer(newPeerHandler(roDB, "peer-tok", func() time.Time { return now }))
	defer srv.Close()

	// Local sql works even when config.toml does not exist.
	missingCfg := filepath.Join(t.TempDir(), "does-not-exist.toml")
	var out bytes.Buffer
	if err := runSQLCommand(context.Background(), []string{`SELECT host FROM traffic WHERE policy = 'DIRECT'`}, missingCfg, dbFile, &out); err != nil {
		t.Fatalf("local sql failed without config: %v", err)
	}
	var got []map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || len(got) != 1 || got[0]["host"] != "a.com" {
		t.Fatalf("local sql output = %q (err=%v)", out.String(), err)
	}

	// Remote sql via --device win-pc.
	cfgFile := filepath.Join(t.TempDir(), "config.toml")
	cfgContent := "controller = \"http://127.0.0.1:9090\"\n[[peers]]\nname = \"win-pc\"\nurl = \"" + srv.URL + "\"\ntoken = \"peer-tok\"\n"
	if err := os.WriteFile(cfgFile, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := runSQLCommand(context.Background(), []string{"--device", "win-pc", `SELECT COUNT(*) AS n FROM traffic`}, cfgFile, dbFile, &out); err != nil {
		t.Fatalf("remote sql failed: %v", err)
	}
	got = nil
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || len(got) != 1 || got[0]["n"] != float64(3) {
		t.Fatalf("remote sql output = %q (err=%v)", out.String(), err)
	}

	// --device all is rejected.
	if err := runSQLCommand(context.Background(), []string{"--device", "all", `SELECT 1`}, cfgFile, dbFile, &out); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Errorf("--device all err = %v", err)
	}

	// Bad argument count produces usageError (exit 2).
	var uerr usageError
	if err := runSQLCommand(context.Background(), []string{}, cfgFile, dbFile, &out); !errors.As(err, &uerr) {
		t.Errorf("empty args err = %v, want usageError", err)
	}
}

func TestFetchAllSnapshotsAndMultiDetail(t *testing.T) {
	now := time.Now()
	localFile := seedTestDB(t, now)
	localRO, err := openReadOnlyDB(localFile)
	if err != nil {
		t.Fatal(err)
	}
	defer localRO.Close()

	peerFile := seedTestDB(t, now)
	peerRO, err := openReadOnlyDB(peerFile)
	if err != nil {
		t.Fatal(err)
	}
	defer peerRO.Close()

	okSrv := httptest.NewServer(newPeerHandler(peerRO, "ok-tok", nil))
	defer okSrv.Close()
	badAuthSrv := httptest.NewServer(newPeerHandler(peerRO, "other-tok", nil))
	defer badAuthSrv.Close()

	peers := []peerConfig{
		{Name: "peer-ok", URL: okSrv.URL, Token: "ok-tok"},
		{Name: "peer-401", URL: badAuthSrv.URL, Token: "wrong-tok"},
	}
	client := newPeerClient()

	// Partial failure: local + peer-ok merge, peer-401 surfaces error.
	ms := fetchAllSnapshots(context.Background(), localRO, peers, client)
	if ms.Local.Error != nil || ms.Local.Snapshot == nil {
		t.Fatalf("local snapshot failed: %+v", ms.Local)
	}
	if ms.Peers[0].Error != nil || ms.Peers[0].Snapshot == nil {
		t.Fatalf("peer-ok failed: %+v", ms.Peers[0])
	}
	if ms.Peers[1].Error == nil || ms.Peers[1].Snapshot != nil {
		t.Fatalf("peer-401 expected error, got: %+v", ms.Peers[1])
	}
	if ms.All == nil || ms.All.Today.Direct != 600 || ms.All.Today.Proxy != 200 {
		t.Fatalf("merged All = %+v, want direct=600 proxy=200", ms.All)
	}

	// All failing -> All must be nil (never fabricate 0 B).
	allFail := fetchAllSnapshots(context.Background(), nil, []peerConfig{peers[1]}, client)
	if allFail.All != nil {
		t.Fatalf("expected nil All when all devices fail, got %+v", allFail.All)
	}

	// fetchMultiDetail merges healthy devices for "all".
	d, err := fetchMultiDetail(context.Background(), localRO, peers, client, allDevices, "today", "policy", "Node 1")
	if err != nil {
		t.Fatalf("fetchMultiDetail(all): %v", err)
	}
	if d.Up != 20 || d.Down != 180 || d.Requests != 2 {
		t.Fatalf("merged detail = %+v, want 20/180/2", d)
	}

	// 3-device mergeDetails does not evict a shared item mid-fold.
	var l1, l2 []item
	for i := range 49 {
		l1 = append(l1, item{Name: "h1-" + string(rune('a'+i/26)) + string(rune('a'+i%26)), Down: int64(200 + i)})
	}
	l1 = append(l1, item{Name: "shared.com", Up: 10, Down: 50, Requests: 1})
	for i := range 50 {
		l2 = append(l2, item{Name: "h2-" + string(rune('a'+i/26)) + string(rune('a'+i%26)), Down: int64(300 + i)})
	}
	l3 := []item{{Name: "shared.com", Up: 100, Down: 400, Requests: 2}}
	md := mergeDetails([]detail{
		{Breakdowns: []breakdown{{Group: "host", Items: l1}}},
		{Breakdowns: []breakdown{{Group: "host", Items: l2}}},
		{Breakdowns: []breakdown{{Group: "host", Items: l3}}},
	})
	if len(md.Breakdowns) != 1 || len(md.Breakdowns[0].Items) != topItems || md.Breakdowns[0].Items[0] != (item{Name: "shared.com", Up: 110, Down: 450, Requests: 3}) {
		t.Fatalf("mergeDetails top item = %+v", md.Breakdowns)
	}
}
