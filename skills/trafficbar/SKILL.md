---
name: trafficbar
description: Query local or peer mihomo proxy and direct network traffic via the trafficbar read-only SQL CLI. Use when the user asks about proxy vs. direct usage, top nodes, domains, processes, time-range trends, or cross-device traffic comparisons.
---

# Trafficbar

Run read-only SQLite queries against `trafficbar` to answer questions about mihomo traffic. Output is a JSON array of row objects on stdout (`[]` when empty).

## Binary

- macOS: `/Applications/trafficbar.app/Contents/MacOS/trafficbar` (or `trafficbar` if on `PATH`)
- Windows (experimental): `%LOCALAPPDATA%\Programs\trafficbar\trafficbar.exe` by default; invoke via pipe/redirect to capture stdout

## Command

```sh
trafficbar sql "<SELECT ...>"
trafficbar sql --device <name> "<SELECT ...>"
```

- Omit `--device` (or pass `--device local`) to query this machine's `~/.local/share/trafficbar/traffic.db` directly without requiring `config.toml`.
- Pass `--device <peer>` to query a peer configured under `[[peers]]` in `~/.config/trafficbar/config.toml`.
- `--device all` is unsupported; run separate queries per device and aggregate results yourself.
- Queries run against a read-only SQLite connection (`mode=ro`, `PRAGMA query_only=1`).

## Schema and Semantics

```sql
CREATE TABLE traffic (
    hour     TEXT NOT NULL, -- 'YYYY-MM-DD HH' in local time; lexicographically comparable
    policy   TEXT NOT NULL, -- exit node (chains[0]); 'unknown' if absent
    host     TEXT NOT NULL, -- domain or 'destinationIP:destinationPort'
    process  TEXT NOT NULL, -- process name; 'source:<ip>' for non-local without process; 'unknown' otherwise
    up       INTEGER NOT NULL, -- bytes uploaded
    down     INTEGER NOT NULL, -- bytes downloaded
    requests INTEGER NOT NULL, -- new connection count
    PRIMARY KEY (hour, policy, host, process)
) WITHOUT ROWID;

CREATE TABLE meta (
    key   TEXT PRIMARY KEY, -- 'last_ok_at' (RFC3339 timestamp of last successful poll)
    value TEXT NOT NULL
);
```

- Traffic classification: `policy = 'DIRECT'` is direct, `policy LIKE 'REJECT%'` is rejected (neither proxy nor direct), all other policies are proxy.
- Neutral values: `'unknown'` and `'source:<ip>'` are stored in place of localized labels.
- Accounting caveats: writes flush every ~10 seconds; connections already open before collector startup and traffic while `trafficbar` is not running are not counted.

## Common Queries

Today's traffic by policy:

```sql
SELECT policy, SUM(up) AS up, SUM(down) AS down, SUM(up + down) AS total, SUM(requests) AS requests
FROM traffic
WHERE hour >= strftime('%Y-%m-%d 00', 'now', 'localtime')
GROUP BY policy
ORDER BY total DESC
LIMIT 20;
```

Last 7 days by process:

```sql
SELECT process, SUM(up + down) AS total, SUM(requests) AS requests
FROM traffic
WHERE hour >= strftime('%Y-%m-%d 00', 'now', 'localtime', '-6 days')
GROUP BY process
ORDER BY total DESC
LIMIT 20;
```

Which policies handled a specific host:

```sql
SELECT policy, SUM(up + down) AS total, SUM(requests) AS requests
FROM traffic
WHERE host LIKE '%github.com%'
GROUP BY policy
ORDER BY total DESC;
```

Last month's proxy vs. direct breakdown:

```sql
SELECT
  COALESCE(SUM(CASE WHEN policy = 'DIRECT' OR policy LIKE 'REJECT%' THEN 0 ELSE up + down END), 0) AS proxy_bytes,
  COALESCE(SUM(CASE WHEN policy = 'DIRECT' THEN up + down ELSE 0 END), 0) AS direct_bytes,
  COALESCE(SUM(up + down), 0) AS total_bytes
FROM traffic
WHERE hour >= strftime('%Y-%m-01 00', 'now', 'localtime', 'start of month', '-1 month')
  AND hour <  strftime('%Y-%m-01 00', 'now', 'localtime', 'start of month');
```

Freshness check:

```sql
SELECT value AS last_ok_at FROM meta WHERE key = 'last_ok_at';
```
