package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	peerTimeout     = 10 * time.Second
	sqlQueryTimeout = 10 * time.Second
	maxSQLBodyBytes = 1 << 20
)

type apiError struct {
	Error string `json:"error"`
}

type sqlRequest struct {
	Query string `json:"query"`
}

func newPeerServer(listen string, roDB *sql.DB, token string) (*http.Server, error) {
	if strings.TrimSpace(listen) == "" {
		return nil, fmt.Errorf("listen address must be set")
	}
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("token must be set when listen is enabled")
	}
	if roDB == nil {
		return nil, fmt.Errorf("read-only database is nil")
	}
	return &http.Server{
		Addr:              listen,
		Handler:           newPeerHandler(roDB, token, time.Now),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
	}, nil
}

func newPeerHandler(roDB *sql.DB, token string, now func() time.Time) http.Handler {
	if now == nil {
		now = time.Now
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/snapshot", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		snap, err := buildSnapshot(r.Context(), roDB, now())
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, snap)
	})

	mux.HandleFunc("/detail", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		q := r.URL.Query()
		periodName := q.Get("period")
		group := q.Get("group")
		if !q.Has("name") {
			writeJSONError(w, http.StatusBadRequest, "missing query parameter: name")
			return
		}
		name := q.Get("name")
		rng, err := periodRange(periodName, now())
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := validateGroup(group); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		d, err := buildDetail(r.Context(), roDB, rng, group, name)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, d)
	})

	mux.HandleFunc("/sql", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req sqlRequest
		dec := json.NewDecoder(io.LimitReader(r.Body, maxSQLBodyBytes))
		if err := dec.Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), sqlQueryTimeout)
		defer cancel()
		rows, err := runSQL(ctx, roDB, req.Query)
		if err != nil {
			status := http.StatusBadRequest
			if ctx.Err() != nil {
				status = http.StatusInternalServerError
			}
			writeJSONError(w, status, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, rows)
	})

	return bearerAuthMiddleware(token, mux)
}

func bearerAuthMiddleware(token string, next http.Handler) http.Handler {
	want := []byte(token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		got, ok := strings.CutPrefix(auth, "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(got), want) != 1 {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, apiError{Error: msg})
}

type peerClient struct {
	http *http.Client
}

func newPeerClient() *peerClient {
	return &peerClient{http: &http.Client{Timeout: peerTimeout}}
}

func (c *peerClient) fetchSnapshot(ctx context.Context, p peerConfig) (snapshot, error) {
	var snap snapshot
	err := c.doJSON(ctx, http.MethodGet, p.URL+"/snapshot", p.Token, nil, &snap)
	return snap, err
}

func (c *peerClient) fetchDetail(ctx context.Context, p peerConfig, periodName, group, name string) (detail, error) {
	params := url.Values{}
	params.Set("period", periodName)
	params.Set("group", group)
	params.Set("name", name)
	var d detail
	err := c.doJSON(ctx, http.MethodGet, p.URL+"/detail?"+params.Encode(), p.Token, nil, &d)
	return d, err
}

func (c *peerClient) fetchSQL(ctx context.Context, p peerConfig, query string) ([]map[string]any, error) {
	var rows []map[string]any
	err := c.doJSON(ctx, http.MethodPost, p.URL+"/sql", p.Token, sqlRequest{Query: query}, &rows)
	return rows, err
}

func (c *peerClient) doJSON(ctx context.Context, method, rawURL, token string, body any, dst any) error {
	var reqBody io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reqBody = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, reqBody)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var apiErr apiError
		if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&apiErr); err == nil && apiErr.Error != "" {
			return fmt.Errorf("%s", apiErr.Error)
		}
		return fmt.Errorf("HTTP %s", resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

type deviceSnapshot struct {
	Name     string
	Snapshot *snapshot
	Error    error
}

type multiSnapshot struct {
	All   *snapshot
	Local deviceSnapshot
	Peers []deviceSnapshot
}

// fetchAllSnapshots concurrently queries the local read-only DB and all peers.
// All merges every healthy device snapshot.
func fetchAllSnapshots(ctx context.Context, roDB *sql.DB, peers []peerConfig, client *peerClient) multiSnapshot {
	out := multiSnapshot{
		Local: deviceSnapshot{Name: localDevice},
		Peers: make([]deviceSnapshot, len(peers)),
	}
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		if roDB == nil {
			out.Local.Error = fmt.Errorf("database not open")
			return
		}
		snap, err := buildSnapshot(ctx, roDB, time.Now())
		if err != nil {
			out.Local.Error = err
			return
		}
		out.Local.Snapshot = &snap
	}()

	for i, p := range peers {
		out.Peers[i].Name = p.Name
		wg.Add(1)
		go func(idx int, peer peerConfig) {
			defer wg.Done()
			snap, err := client.fetchSnapshot(ctx, peer)
			if err != nil {
				out.Peers[idx].Error = err
				return
			}
			out.Peers[idx].Snapshot = &snap
		}(i, p)
	}
	wg.Wait()

	var ok []snapshot
	if out.Local.Snapshot != nil {
		ok = append(ok, *out.Local.Snapshot)
	}
	for _, p := range out.Peers {
		if p.Snapshot != nil {
			ok = append(ok, *p.Snapshot)
		}
	}
	if len(ok) > 0 {
		merged := mergeSnapshots(ok)
		out.All = &merged
	}
	return out
}

// fetchMultiDetail fetches detail for "local", a named peer, or "all" (merging
// local + all reachable peers).
func fetchMultiDetail(ctx context.Context, roDB *sql.DB, peers []peerConfig, client *peerClient, device, periodName, group, name string) (detail, error) {
	rng, err := periodRange(periodName, time.Now())
	if err != nil {
		return detail{}, err
	}
	if err := validateGroup(group); err != nil {
		return detail{}, err
	}

	localQuery := func() (detail, error) {
		if roDB == nil {
			return detail{}, fmt.Errorf("database not open")
		}
		return buildDetail(ctx, roDB, rng, group, name)
	}

	if device == localDevice {
		return localQuery()
	}
	if device != allDevices {
		p, ok := findPeer(peers, device)
		if !ok {
			return detail{}, fmt.Errorf("unknown device %q", device)
		}
		return client.fetchDetail(ctx, p, periodName, group, name)
	}

	results := make([]*detail, 1+len(peers))
	errs := make([]error, 1+len(peers))
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		d, err := localQuery()
		if err != nil {
			errs[0] = err
			return
		}
		results[0] = &d
	}()

	for i, p := range peers {
		wg.Add(1)
		go func(idx int, peer peerConfig) {
			defer wg.Done()
			d, err := client.fetchDetail(ctx, peer, periodName, group, name)
			if err != nil {
				errs[idx] = err
				return
			}
			results[idx] = &d
		}(i+1, p)
	}
	wg.Wait()

	var ok []detail
	var firstErr error
	for i, d := range results {
		if d != nil {
			ok = append(ok, *d)
		} else if firstErr == nil {
			firstErr = errs[i]
		}
	}
	if len(ok) == 0 {
		return detail{}, firstErr
	}
	return mergeDetails(ok), nil
}
