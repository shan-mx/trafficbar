package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"
)

const (
	pollInterval  = time.Second
	flushInterval = 10 * time.Second
	retryInterval = 5 * time.Second
)

var errControllerUnauthorized = errors.New("controller: 401 Unauthorized")

type mihomoConn struct {
	ID       string   `json:"id"`
	Upload   int64    `json:"upload"`
	Download int64    `json:"download"`
	Chains   []string `json:"chains"`
	Metadata struct {
		Host            string `json:"host"`
		DestinationIP   string `json:"destinationIP"`
		DestinationPort string `json:"destinationPort"`
		Process         string `json:"process"`
		SourceIP        string `json:"sourceIP"`
	} `json:"metadata"`
}

type dims struct{ policy, host, process string }

type bucketKey struct {
	hour string
	dims
}

type counts struct{ up, down, requests int64 }

type tracked struct {
	up, down int64
	dims
}

type collector struct {
	client  *http.Client
	url     string
	secret  string
	db      *sql.DB
	now     func() time.Time
	active  map[string]tracked
	pending map[bucketKey]*counts
	lastOK  time.Time
}

func newCollector(cfg config, db *sql.DB) *collector {
	return &collector{
		client:  &http.Client{Timeout: 4 * time.Second},
		url:     cfg.Controller + "/connections",
		secret:  cfg.Secret,
		db:      db,
		now:     time.Now,
		active:  map[string]tracked{},
		pending: map[bucketKey]*counts{},
	}
}

// collectorStatus stores the latest collector health snapshot for UI readers.
type collectorStatus struct {
	mu     sync.Mutex
	err    error
	errAt  time.Time
	lastOK time.Time
}

type statusSnapshot struct {
	Err    error
	ErrAt  time.Time
	LastOK time.Time
}

func (st *collectorStatus) recordOK(at time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.err = nil
	st.errAt = time.Time{}
	st.lastOK = at
}

func (st *collectorStatus) recordErr(err error, at time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.err = err
	st.errAt = at
}

func (st *collectorStatus) get() statusSnapshot {
	st.mu.Lock()
	defer st.mu.Unlock()
	return statusSnapshot{Err: st.err, ErrAt: st.errAt, LastOK: st.lastOK}
}

// collectLoop polls mihomo continuously until ctx is canceled.
// On poll or flush errors it flushes any buffered counts, records the failure
// for UI display, waits retryInterval, and starts a fresh collector baseline.
func collectLoop(ctx context.Context, cfg config, db *sql.DB, st *collectorStatus) {
	collectLoopWithIntervals(ctx, cfg, db, st, pollInterval, flushInterval, retryInterval)
}

func collectLoopWithIntervals(ctx context.Context, cfg config, db *sql.DB, st *collectorStatus, pollEvery, flushEvery, retryEvery time.Duration) {
	for {
		c := newCollector(cfg, db)
		err := runCollector(ctx, c, st, pollEvery, flushEvery)
		if ctx.Err() != nil {
			return
		}
		st.recordErr(err, time.Now())
		timer := time.NewTimer(retryEvery)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func runCollector(ctx context.Context, c *collector, st *collectorStatus, pollEvery, flushEvery time.Duration) error {
	poll := time.NewTicker(pollEvery)
	defer poll.Stop()
	flush := time.NewTicker(flushEvery)
	defer flush.Stop()

	for {
		select {
		case <-ctx.Done():
			return c.flush()
		case <-flush.C:
			if err := c.flush(); err != nil {
				return err
			}
		case <-poll.C:
			if err := c.poll(ctx); err != nil {
				if ferr := c.flush(); ferr != nil {
					return fmt.Errorf("%w; flush: %v", err, ferr)
				}
				return err
			}
			st.recordOK(c.lastOK)
		}
	}
}

// poll fetches active connections once and accumulates byte deltas.
// Connections already open on the first poll only establish a baseline, since
// their earlier bytes cannot be attributed to an hour.
func (c *collector) poll(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return err
	}
	if c.secret != "" {
		req.Header.Set("Authorization", "Bearer "+c.secret)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return errControllerUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("controller: %s", resp.Status)
	}
	var payload struct {
		Connections []mihomoConn `json:"connections"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return fmt.Errorf("decode connections: %w", err)
	}

	now := c.now()
	hour := now.Format(hourLayout)
	seen := make(map[string]tracked, len(payload.Connections))
	for _, conn := range payload.Connections {
		prev, known := c.active[conn.ID]
		if !known {
			prev = tracked{dims: connDims(conn)}
			if !c.lastOK.IsZero() {
				c.add(hour, prev.dims, counts{requests: 1})
			} else {
				prev.up, prev.down = conn.Upload, conn.Download
			}
		}
		c.add(hour, prev.dims, counts{
			up:   delta(prev.up, conn.Upload),
			down: delta(prev.down, conn.Download),
		})
		seen[conn.ID] = tracked{up: conn.Upload, down: conn.Download, dims: prev.dims}
	}
	c.active = seen
	c.lastOK = now
	return nil
}

// checkController polls the controller once without recording traffic.
func checkController(ctx context.Context, cfg config) error {
	return newCollector(cfg, nil).poll(ctx)
}

// delta treats a shrinking counter as a reset and counts the new value.
func delta(prev, cur int64) int64 {
	if cur < prev {
		return cur
	}
	return cur - prev
}

func (c *collector) add(hour string, d dims, v counts) {
	if v == (counts{}) {
		return
	}
	k := bucketKey{hour, d}
	b := c.pending[k]
	if b == nil {
		b = &counts{}
		c.pending[k] = b
	}
	b.up += v.up
	b.down += v.down
	b.requests += v.requests
}

func (c *collector) flush() error {
	if c.lastOK.IsZero() {
		return nil
	}
	tx, err := c.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for k, v := range c.pending {
		if _, err := tx.Exec(`
			INSERT INTO traffic (hour, policy, host, process, up, down, requests)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (hour, policy, host, process) DO UPDATE SET
				up = up + excluded.up,
				down = down + excluded.down,
				requests = requests + excluded.requests`,
			k.hour, k.policy, k.host, k.process, v.up, v.down, v.requests); err != nil {
			return fmt.Errorf("write traffic: %w", err)
		}
	}
	if _, err := tx.Exec(`
		INSERT INTO meta (key, value) VALUES ('last_ok_at', ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
		c.lastOK.Format(time.RFC3339)); err != nil {
		return fmt.Errorf("write meta: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	clear(c.pending)
	return nil
}

func connDims(conn mihomoConn) dims {
	policy := "unknown"
	if len(conn.Chains) > 0 && conn.Chains[0] != "" {
		policy = conn.Chains[0]
	}
	m := conn.Metadata
	host := m.Host
	if host == "" {
		host = net.JoinHostPort(m.DestinationIP, m.DestinationPort)
	}
	process := m.Process
	if process == "" {
		if isLocalSource(m.SourceIP) {
			process = "unknown"
		} else {
			process = "source:" + m.SourceIP
		}
	}
	return dims{policy, host, process}
}

// mihomo's default TUN address ranges; traffic from them is local.
var tunNets = []*net.IPNet{
	{IP: net.IPv4(198, 18, 0, 0), Mask: net.CIDRMask(15, 32)},
	{IP: net.ParseIP("fdfe:dcba:9876::"), Mask: net.CIDRMask(126, 128)},
}

func isLocalSource(ip string) bool {
	parsed := net.ParseIP(ip)
	if parsed == nil || parsed.IsLoopback() {
		return true
	}
	for _, n := range tunNets {
		if n.Contains(parsed) {
			return true
		}
	}
	return false
}
