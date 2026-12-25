package main

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sort"
	"time"
)

const topItems = 50

// groups are the traffic columns a period can be broken down by. Values come
// from this fixed list only, so they are safe to splice into SQL.
var groups = []string{"policy", "host", "process"}

const (
	proxyBytesSQL  = `CASE WHEN policy = 'DIRECT' OR policy LIKE 'REJECT%' THEN 0 ELSE up + down END`
	directBytesSQL = `CASE WHEN policy = 'DIRECT' THEN up + down ELSE 0 END`
)

type item struct {
	Name     string `json:"name"`
	Up       int64  `json:"up"`
	Down     int64  `json:"down"`
	Requests int64  `json:"requests"`
}

type slot struct {
	Proxy  int64 `json:"proxy"`
	Direct int64 `json:"direct"`
}

type period struct {
	Up       int64 `json:"up"`
	Down     int64 `json:"down"`
	Requests int64 `json:"requests"`
	Proxy    int64 `json:"proxy"`
	Direct   int64 `json:"direct"`
	// Series has one slot per hour (today) or per day (months).
	Series  []slot `json:"series"`
	Policy  []item `json:"policy"`
	Host    []item `json:"host"`
	Process []item `json:"process"`
}

type snapshot struct {
	LastOKAt  time.Time `json:"last_ok_at"`
	Today     period    `json:"today"`
	Month     period    `json:"month"`
	LastMonth period    `json:"last_month"`
}

type breakdown struct {
	Group string `json:"group"`
	Items []item `json:"items"`
}

// detail is one item's traffic split by the two other groups.
type detail struct {
	Up         int64       `json:"up"`
	Down       int64       `json:"down"`
	Requests   int64       `json:"requests"`
	Breakdowns []breakdown `json:"breakdowns"`
}

// timeRange is a half-open [lo, hi) range of hour keys.
type timeRange struct {
	lo, hi string
	slots  int
	hourly bool
}

func validateGroup(group string) error {
	if !slices.Contains(groups, group) {
		return fmt.Errorf("unknown group %q (want policy, host or process)", group)
	}
	return nil
}

func periodRange(name string, now time.Time) (timeRange, error) {
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	var from, to time.Time
	switch name {
	case "today":
		return timeRange{day.Format(hourLayout), day.AddDate(0, 0, 1).Format(hourLayout), 24, true}, nil
	case "month":
		from, to = month, month.AddDate(0, 1, 0)
	case "last_month":
		from, to = month.AddDate(0, -1, 0), month
	default:
		return timeRange{}, fmt.Errorf("unknown period %q (want today, month or last_month)", name)
	}
	return timeRange{from.Format(hourLayout), to.Format(hourLayout), to.AddDate(0, 0, -1).Day(), false}, nil
}

func buildSnapshot(ctx context.Context, db *sql.DB, now time.Time) (snapshot, error) {
	var snap snapshot
	var lastOK string
	err := db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'last_ok_at'`).Scan(&lastOK)
	switch {
	case err == sql.ErrNoRows:
	case err != nil:
		return snap, err
	default:
		if snap.LastOKAt, err = time.Parse(time.RFC3339, lastOK); err != nil {
			return snap, err
		}
	}
	for _, p := range []struct {
		name string
		dst  *period
	}{{"today", &snap.Today}, {"month", &snap.Month}, {"last_month", &snap.LastMonth}} {
		r, err := periodRange(p.name, now)
		if err != nil {
			return snap, err
		}
		if *p.dst, err = queryPeriod(ctx, db, r); err != nil {
			return snap, err
		}
	}
	return snap, nil
}

func queryPeriod(ctx context.Context, db *sql.DB, r timeRange) (period, error) {
	p := period{}
	err := db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(up), 0), COALESCE(SUM(down), 0), COALESCE(SUM(requests), 0),
			COALESCE(SUM(`+proxyBytesSQL+`), 0), COALESCE(SUM(`+directBytesSQL+`), 0)
		FROM traffic WHERE hour >= ? AND hour < ?`, r.lo, r.hi).
		Scan(&p.Up, &p.Down, &p.Requests, &p.Proxy, &p.Direct)
	if err != nil {
		return p, fmt.Errorf("totals: %w", err)
	}

	slotExpr := `CAST(substr(hour, 9, 2) AS INTEGER) - 1`
	if r.hourly {
		slotExpr = `CAST(substr(hour, 12, 2) AS INTEGER)`
	}
	p.Series = make([]slot, r.slots)
	rows, err := db.QueryContext(ctx, `SELECT `+slotExpr+`, SUM(`+proxyBytesSQL+`), SUM(`+directBytesSQL+`)
		FROM traffic WHERE hour >= ? AND hour < ? GROUP BY 1`, r.lo, r.hi)
	if err != nil {
		return p, fmt.Errorf("series: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var i int
		var s slot
		if err := rows.Scan(&i, &s.Proxy, &s.Direct); err != nil {
			return p, err
		}
		if i >= 0 && i < len(p.Series) {
			p.Series[i] = s
		}
	}
	if err := rows.Err(); err != nil {
		return p, err
	}

	for i, dst := range []*[]item{&p.Policy, &p.Host, &p.Process} {
		if *dst, err = topBy(ctx, db, r, groups[i], "", ""); err != nil {
			return p, err
		}
	}
	return p, nil
}

func buildDetail(ctx context.Context, db *sql.DB, r timeRange, group, name string) (detail, error) {
	if err := validateGroup(group); err != nil {
		return detail{}, err
	}
	d := detail{Breakdowns: []breakdown{}}
	err := db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(up), 0), COALESCE(SUM(down), 0), COALESCE(SUM(requests), 0)
		FROM traffic WHERE hour >= ? AND hour < ? AND `+group+` = ?`, r.lo, r.hi, name).
		Scan(&d.Up, &d.Down, &d.Requests)
	if err != nil {
		return d, fmt.Errorf("detail totals: %w", err)
	}
	for _, g := range groups {
		if g == group {
			continue
		}
		items, err := topBy(ctx, db, r, g, group, name)
		if err != nil {
			return d, err
		}
		d.Breakdowns = append(d.Breakdowns, breakdown{g, items})
	}
	return d, nil
}

// topBy ranks values of col by total bytes, optionally only rows where
// filterCol = filterVal. Both columns must come from groups.
func topBy(ctx context.Context, db *sql.DB, r timeRange, col, filterCol, filterVal string) ([]item, error) {
	filter := "1"
	args := []any{r.lo, r.hi}
	if filterCol != "" {
		filter = filterCol + " = ?"
		args = append(args, filterVal)
	}
	rows, err := db.QueryContext(ctx, `
		SELECT `+col+`, SUM(up), SUM(down), SUM(requests) FROM traffic
		WHERE hour >= ? AND hour < ? AND `+filter+`
		GROUP BY 1 ORDER BY SUM(up + down) DESC LIMIT ?`,
		append(args, topItems)...)
	if err != nil {
		return nil, fmt.Errorf("top %s: %w", col, err)
	}
	defer rows.Close()
	items := []item{}
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.Name, &it.Up, &it.Down, &it.Requests); err != nil {
			return nil, err
		}
		items = append(items, it)
	}
	return items, rows.Err()
}

func mergeSnapshots(snaps []snapshot) snapshot {
	today := make([]period, len(snaps))
	month := make([]period, len(snaps))
	lastMonth := make([]period, len(snaps))
	for i, s := range snaps {
		today[i], month[i], lastMonth[i] = s.Today, s.Month, s.LastMonth
	}
	return snapshot{
		Today:     mergePeriods(today),
		Month:     mergePeriods(month),
		LastMonth: mergePeriods(lastMonth),
	}
}

func mergePeriods(ps []period) period {
	var out period
	seriesLen := 0
	policies := make([][]item, len(ps))
	hosts := make([][]item, len(ps))
	procs := make([][]item, len(ps))
	for i, p := range ps {
		out.Up += p.Up
		out.Down += p.Down
		out.Requests += p.Requests
		out.Proxy += p.Proxy
		out.Direct += p.Direct
		seriesLen = max(seriesLen, len(p.Series))
		policies[i], hosts[i], procs[i] = p.Policy, p.Host, p.Process
	}
	out.Series = make([]slot, seriesLen)
	for _, p := range ps {
		for i, v := range p.Series {
			out.Series[i].Proxy += v.Proxy
			out.Series[i].Direct += v.Direct
		}
	}
	out.Policy = mergeItems(policies)
	out.Host = mergeItems(hosts)
	out.Process = mergeItems(procs)
	return out
}

func mergeDetails(ds []detail) detail {
	out := detail{Breakdowns: []breakdown{}}
	byGroup := map[string][][]item{}
	var order []string
	for _, d := range ds {
		out.Up += d.Up
		out.Down += d.Down
		out.Requests += d.Requests
		for _, bd := range d.Breakdowns {
			if _, seen := byGroup[bd.Group]; !seen {
				order = append(order, bd.Group)
			}
			byGroup[bd.Group] = append(byGroup[bd.Group], bd.Items)
		}
	}
	for _, g := range order {
		out.Breakdowns = append(out.Breakdowns, breakdown{g, mergeItems(byGroup[g])})
	}
	return out
}

func mergeItems(lists [][]item) []item {
	index := map[string]int{}
	out := []item{}
	for _, list := range lists {
		for _, it := range list {
			if i, ok := index[it.Name]; ok {
				out[i].Up += it.Up
				out[i].Down += it.Down
				out[i].Requests += it.Requests
				continue
			}
			index[it.Name] = len(out)
			out = append(out, it)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Up+out[i].Down > out[j].Up+out[j].Down })
	if len(out) > topItems {
		out = out[:topItems]
	}
	return out
}
