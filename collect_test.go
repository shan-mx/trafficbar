package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCollectorAccountingAndNeutralNormalization(t *testing.T) {
	type conn struct {
		id, policy, host, process, src string
		up, down                       int64
	}
	steps := [][]conn{
		// Baseline: already open, its 1000 bytes predate the collector.
		{{"a", "DIRECT", "a.com", "curl", "127.0.0.1", 500, 500}},
		// a grows; b appears with empty policy and TUN source; c comes from a VM.
		{
			{"a", "DIRECT", "a.com", "curl", "127.0.0.1", 600, 700},
			{"b", "", "b.com", "", "198.18.0.1", 10, 90},
			{"c", "Node 1", "c.com", "", "192.168.64.3", 0, 50},
		},
		// a's counter resets (mihomo restart reused id), b closes, c grows.
		{
			{"a", "DIRECT", "a.com", "curl", "127.0.0.1", 5, 5},
			{"c", "Node 1", "c.com", "", "192.168.64.3", 0, 80},
		},
	}

	step := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer s3cret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var out []map[string]any
		for _, c := range steps[step] {
			var chains []string
			if c.policy != "" {
				chains = []string{c.policy}
			}
			out = append(out, map[string]any{
				"id": c.id, "upload": c.up, "download": c.down, "chains": chains,
				"metadata": map[string]any{"host": c.host, "process": c.process, "sourceIP": c.src},
			})
		}
		json.NewEncoder(w).Encode(map[string]any{"connections": out})
	}))
	defer srv.Close()

	dbPath := filepath.Join(t.TempDir(), "traffic.db")
	db, err := openDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Date(2026, 12, 19, 9, 30, 0, 0, time.Local)
	c := newCollector(config{Controller: srv.URL, Secret: "s3cret"}, db)
	c.now = func() time.Time { return now }
	for step = range steps {
		if err := c.poll(context.Background()); err != nil {
			t.Fatalf("poll %d: %v", step, err)
		}
	}
	if err := c.flush(); err != nil {
		t.Fatal(err)
	}

	ro, err := openReadOnlyDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()

	rows, err := runSQL(context.Background(), ro, `SELECT policy, host, process, up, down, requests FROM traffic ORDER BY host`)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows = %+v, want 3 rows", rows)
	}
	want := []struct {
		policy, host, process string
		up, down, requests    int64
	}{
		{"DIRECT", "a.com", "curl", 105, 205, 0},
		{"unknown", "b.com", "unknown", 10, 90, 1},
		{"Node 1", "c.com", "source:192.168.64.3", 0, 80, 1},
	}
	for i, w := range want {
		r := rows[i]
		if r["policy"] != w.policy || r["host"] != w.host || r["process"] != w.process ||
			r["up"] != w.up || r["down"] != w.down || r["requests"] != w.requests {
			t.Errorf("row[%d] = %+v, want %+v", i, r, w)
		}
	}
}

func TestCollectorOmitsAuthHeaderWhenSecretEmpty(t *testing.T) {
	var sawAuth bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Header["Authorization"]; ok {
			sawAuth = true
		}
		json.NewEncoder(w).Encode(map[string]any{"connections": []any{}})
	}))
	defer srv.Close()

	db, err := openDB(filepath.Join(t.TempDir(), "traffic.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	c := newCollector(config{Controller: srv.URL}, db)
	if err := c.poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sawAuth {
		t.Fatal("expected no Authorization header when secret is empty")
	}
}

func TestCollectorFlushesOnPollErrorAndTracksStatus(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		switch n {
		case 1:
			json.NewEncoder(w).Encode(map[string]any{"connections": []any{}})
		case 2:
			json.NewEncoder(w).Encode(map[string]any{
				"connections": []map[string]any{{
					"id": "x", "upload": 12, "download": 34, "chains": []string{"DIRECT"},
					"metadata": map[string]any{"host": "example.com", "process": "curl", "sourceIP": "127.0.0.1"},
				}},
			})
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()

	dbPath := filepath.Join(t.TempDir(), "traffic.db")
	db, err := openDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	st := &collectorStatus{}
	c := newCollector(config{Controller: srv.URL}, db)
	err = runCollector(context.Background(), c, st, 10*time.Millisecond, time.Hour)
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("runCollector err = %v, want 503 error", err)
	}
	if st.get().LastOK.IsZero() {
		t.Fatal("expected lastOK to be recorded before poll failure")
	}

	ro, err := openReadOnlyDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	rows, err := runSQL(context.Background(), ro, `SELECT up, down, requests FROM traffic WHERE host = 'example.com'`)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0]["up"] != int64(12) || rows[0]["down"] != int64(34) || rows[0]["requests"] != int64(1) {
		t.Fatalf("flushed rows = %+v, want 12/34/1", rows)
	}
}

func TestConfigValidation(t *testing.T) {
	_, err := loadConfig(filepath.Join(t.TempDir(), "missing.toml"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing config err = %v, want os.ErrNotExist", err)
	}

	cases := []struct {
		name string
		toml string
		want string
	}{
		{"missing controller", `secret = "x"`, "controller must be set"},
		{"listen without token", "controller = \"http://127.0.0.1:9090\"\nlisten = \"0.0.0.0:9091\"", "token must be set"},
		{"reserved peer local", "controller = \"http://127.0.0.1:9090\"\n[[peers]]\nname = \"local\"\nurl = \"http://1.2.3.4:9091\"\ntoken = \"t\"", "reserved"},
		{"reserved peer all", "controller = \"http://127.0.0.1:9090\"\n[[peers]]\nname = \"all\"\nurl = \"http://1.2.3.4:9091\"\ntoken = \"t\"", "reserved"},
		{"duplicate peer", "controller = \"http://127.0.0.1:9090\"\n[[peers]]\nname = \"pc\"\nurl = \"http://1.2.3.4:9091\"\ntoken = \"t\"\n[[peers]]\nname = \"pc\"\nurl = \"http://1.2.3.5:9091\"\ntoken = \"t2\"", "duplicate"},
		{"incomplete peer", "controller = \"http://127.0.0.1:9090\"\n[[peers]]\nname = \"pc\"\nurl = \"http://1.2.3.4:9091\"", "must all be set"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(p, []byte(tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := loadConfig(p)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want substring %q", err, tc.want)
			}
		})
	}

	p := filepath.Join(t.TempDir(), "valid.toml")
	valid := `
controller = "http://127.0.0.1:9090/"
listen = "0.0.0.0:9091"
token = "tok"
[[peers]]
name = "win-pc"
url = "http://192.168.1.20:9091/"
token = "ptok"
`
	if err := os.WriteFile(p, []byte(valid), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(p)
	if err != nil {
		t.Fatalf("valid config failed: %v", err)
	}
	if cfg.Controller != "http://127.0.0.1:9090" || cfg.Peers[0].URL != "http://192.168.1.20:9091" {
		t.Fatalf("trailing slashes not trimmed: %+v", cfg)
	}
}

func TestInitialConfigLoadsBackAndNeverOverwrites(t *testing.T) {
	p := filepath.Join(t.TempDir(), "trafficbar", "config.toml")
	want := config{Controller: "http://127.0.0.1:9090", Secret: `a"b\c`}
	if err := writeInitialConfig(p, want); err != nil {
		t.Fatal(err)
	}
	got, err := loadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if got.Controller != want.Controller || got.Secret != want.Secret {
		t.Fatalf("loaded %+v, want %+v", got, want)
	}
	if err := writeInitialConfig(p, config{Controller: "http://other"}); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second write err = %v, want os.ErrExist", err)
	}
}

func TestReadOnlySQLRejectsWritesAndReturnsEmptyArray(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "traffic.db")
	rw, err := openDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rw.Exec(`INSERT INTO traffic VALUES ('2026-12-19 09','DIRECT','a.com','curl',1,2,3)`); err != nil {
		t.Fatal(err)
	}
	rw.Close()

	ro, err := openReadOnlyDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()

	rows, err := runSQL(context.Background(), ro, `SELECT * FROM traffic WHERE host = 'none'`)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(rows)
	if err != nil || string(raw) != "[]" {
		t.Fatalf("empty query JSON = %s (err=%v), want []", raw, err)
	}

	otherDB := filepath.Join(t.TempDir(), "other.db")
	other, err := openDB(otherDB)
	if err != nil {
		t.Fatal(err)
	}
	other.Close()
	vacuumOut := filepath.Join(t.TempDir(), "exfil.db")

	for _, stmt := range []string{
		`DELETE FROM traffic`,
		`UPDATE traffic SET up = 999`,
		`INSERT INTO traffic VALUES ('2026-12-19 10','DIRECT','b.com','curl',1,2,3)`,
		`DROP TABLE traffic`,
		`PRAGMA query_only = 0`,
		`ATTACH DATABASE '` + filepath.ToSlash(otherDB) + `' AS ext`,
		`VACUUM INTO '` + filepath.ToSlash(vacuumOut) + `'`,
	} {
		if _, err := runSQL(context.Background(), ro, stmt); err == nil {
			t.Errorf("expected read-only error for %q", stmt)
		}
	}
	if _, err := os.Stat(vacuumOut); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("VACUUM INTO created file %s", vacuumOut)
	}

	check, err := runSQL(context.Background(), ro, `SELECT COUNT(*) AS n FROM traffic`)
	if err != nil || len(check) != 1 || check[0]["n"] != int64(1) {
		t.Fatalf("data modified after rejected writes: %+v (err=%v)", check, err)
	}
}

func TestMergeSnapshotsThreeDevicesDoesNotEvictMidFold(t *testing.T) {
	var d1, d2 []item
	for i := range 49 {
		d1 = append(d1, item{Name: "d1-" + string(rune('a'+i/26)) + string(rune('a'+i%26)), Down: int64(200 + i), Requests: 1})
	}
	d1 = append(d1, item{Name: "shared", Up: 10, Down: 50, Requests: 2})
	for i := range 50 {
		d2 = append(d2, item{Name: "d2-" + string(rune('a'+i/26)) + string(rune('a'+i%26)), Down: int64(300 + i), Requests: 1})
	}
	d3 := []item{{Name: "shared", Up: 100, Down: 400, Requests: 3}}

	merged := mergeSnapshots([]snapshot{
		{Today: period{Host: d1}},
		{Today: period{Host: d2}},
		{Today: period{Host: d3}},
	})
	got := merged.Today.Host
	if len(got) != topItems {
		t.Fatalf("len(host) = %d, want %d", len(got), topItems)
	}
	wantTop := item{Name: "shared", Up: 110, Down: 450, Requests: 5}
	if got[0] != wantTop {
		t.Errorf("top item = %+v, want %+v", got[0], wantTop)
	}
}

func TestCollectLoopRecoversWithFreshBaseline(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			// Initial poll fails -> triggers error recording + retry.
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			// Reconnected baseline: pre-existing 500 bytes must not be counted.
			json.NewEncoder(w).Encode(map[string]any{
				"connections": []map[string]any{{
					"id": "a", "upload": 200, "download": 300, "chains": []string{"DIRECT"},
					"metadata": map[string]any{"host": "a.com", "process": "curl", "sourceIP": "127.0.0.1"},
				}},
			})
		default:
			// Growth after recovery: only +10/+20 should be recorded.
			json.NewEncoder(w).Encode(map[string]any{
				"connections": []map[string]any{{
					"id": "a", "upload": 210, "download": 320, "chains": []string{"DIRECT"},
					"metadata": map[string]any{"host": "a.com", "process": "curl", "sourceIP": "127.0.0.1"},
				}},
			})
		}
	}))
	defer srv.Close()

	dbFile := filepath.Join(t.TempDir(), "traffic.db")
	db, err := openDB(dbFile)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	ctx, cancel := context.WithCancel(context.Background())
	st := &collectorStatus{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		collectLoopWithIntervals(ctx, config{Controller: srv.URL}, db, st, 15*time.Millisecond, time.Hour, 20*time.Millisecond)
	}()

	// Wait until we observe the error recorded, then recovery clearing it.
	deadline := time.Now().Add(2 * time.Second)
	sawErr := false
	recovered := false
	for time.Now().Before(deadline) {
		snap := st.get()
		if snap.Err != nil {
			sawErr = true
		}
		if sawErr && snap.Err == nil && !snap.LastOK.IsZero() && calls.Load() >= 3 {
			recovered = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done

	if !sawErr {
		t.Fatal("expected collectLoop to record poll error before recovery")
	}
	if !recovered {
		t.Fatalf("expected collectLoop to recover and clear error (calls=%d, st=%+v)", calls.Load(), st.get())
	}

	ro, err := openReadOnlyDB(dbFile)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	rows, err := runSQL(context.Background(), ro, `SELECT up, down, requests FROM traffic WHERE host = 'a.com'`)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0]["up"] != int64(10) || rows[0]["down"] != int64(20) || rows[0]["requests"] != int64(0) {
		t.Fatalf("recovered rows = %+v, want delta 10/20/0", rows)
	}
}
