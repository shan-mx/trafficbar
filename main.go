// Command trafficbar records mihomo traffic in-process, serves optional
// read-only peer HTTP endpoints, runs read-only SQL queries, and displays
// traffic summaries in a native tray flyout.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
)

const (
	localDevice = "local"
	allDevices  = "all"
)

const usage = `usage:
  trafficbar                                  start the tray app
  trafficbar sql "<SELECT ...>"               run a read-only SQL query on the local database
  trafficbar sql --device <name> "<SELECT>"   run a read-only SQL query on local or a configured peer`

type peerConfig struct {
	Name  string `toml:"name"`
	URL   string `toml:"url"`
	Token string `toml:"token"`
}

type config struct {
	Controller string       `toml:"controller"`
	Secret     string       `toml:"secret"`
	Listen     string       `toml:"listen"`
	Token      string       `toml:"token"`
	Peers      []peerConfig `toml:"peers"`
}

func homePath(parts ...string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		panic(err)
	}
	return filepath.Join(append([]string{home}, parts...)...)
}

func configPath() string { return homePath(".config", "trafficbar", "config.toml") }
func dbPath() string     { return homePath(".local", "share", "trafficbar", "traffic.db") }

func loadConfig(path string) (config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return config{}, fmt.Errorf("read config: %w", err)
	}
	var cfg config
	if _, err := toml.Decode(string(data), &cfg); err != nil {
		return config{}, fmt.Errorf("parse config: %w", err)
	}
	if err := validateConfig(&cfg); err != nil {
		return config{}, err
	}
	return cfg, nil
}

func validateConfig(cfg *config) error {
	cfg.Controller = strings.TrimRight(strings.TrimSpace(cfg.Controller), "/")
	cfg.Secret = strings.TrimSpace(cfg.Secret)
	cfg.Listen = strings.TrimSpace(cfg.Listen)
	cfg.Token = strings.TrimSpace(cfg.Token)

	if cfg.Controller == "" {
		return fmt.Errorf("controller must be set")
	}
	if cfg.Listen != "" && cfg.Token == "" {
		return fmt.Errorf("token must be set when listen is enabled")
	}
	seen := make(map[string]struct{}, len(cfg.Peers))
	for i := range cfg.Peers {
		p := &cfg.Peers[i]
		p.Name = strings.TrimSpace(p.Name)
		p.URL = strings.TrimRight(strings.TrimSpace(p.URL), "/")
		p.Token = strings.TrimSpace(p.Token)
		if p.Name == "" || p.URL == "" || p.Token == "" {
			return fmt.Errorf("peers[%d]: name, url and token must all be set", i)
		}
		if p.Name == allDevices || p.Name == localDevice {
			return fmt.Errorf("peers[%d]: %q is a reserved device name", i, p.Name)
		}
		if _, dup := seen[p.Name]; dup {
			return fmt.Errorf("peers[%d]: duplicate peer name %q", i, p.Name)
		}
		seen[p.Name] = struct{}{}
	}
	return nil
}

// writeInitialConfig creates path with the controller settings entered in
// first-run setup. It never overwrites an existing file.
func writeInitialConfig(path string, cfg config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = toml.NewEncoder(f).Encode(struct {
		Controller string `toml:"controller"`
		Secret     string `toml:"secret"`
	}{cfg.Controller, cfg.Secret})
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

type usageError struct{ err error }

func (e usageError) Error() string { return e.err.Error() }

func main() {
	if len(os.Args) == 1 {
		runApp()
		return
	}
	if os.Args[1] != "sql" {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	err := runSQLCommand(context.Background(), os.Args[2:], configPath(), dbPath(), os.Stdout)
	if err != nil {
		var uerr usageError
		if errors.As(err, &uerr) {
			fmt.Fprintln(os.Stderr, usage)
			os.Exit(2)
		}
		fmt.Fprintln(os.Stderr, "trafficbar:", err)
		os.Exit(1)
	}
}

func runSQLCommand(ctx context.Context, args []string, cfgFile, dbFile string, stdout io.Writer) error {
	fs := flag.NewFlagSet("sql", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	device := fs.String("device", "", "target device")
	if err := fs.Parse(args); err != nil {
		return usageError{err}
	}
	if fs.NArg() != 1 {
		return usageError{fmt.Errorf("sql requires exactly 1 query argument")}
	}
	query := fs.Arg(0)

	var rows []map[string]any
	var err error
	target := strings.TrimSpace(*device)
	switch target {
	case "", localDevice:
		if _, statErr := os.Stat(dbFile); errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("no database at %s; start the trafficbar app first to record traffic", dbFile)
		}
		roDB, openErr := openReadOnlyDB(dbFile)
		if openErr != nil {
			return openErr
		}
		defer roDB.Close()
		qctx, cancel := context.WithTimeout(ctx, sqlQueryTimeout)
		defer cancel()
		rows, err = runSQL(qctx, roDB, query)
	case allDevices:
		return fmt.Errorf("--device all is not supported; query each device separately")
	default:
		cfg, cfgErr := loadConfig(cfgFile)
		if cfgErr != nil {
			return cfgErr
		}
		peer, ok := findPeer(cfg.Peers, target)
		if !ok {
			return fmt.Errorf("unknown device %q", target)
		}
		rows, err = newPeerClient().fetchSQL(ctx, peer, query)
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(rows)
}

func findPeer(peers []peerConfig, name string) (peerConfig, bool) {
	for _, p := range peers {
		if p.Name == name {
			return p, true
		}
	}
	return peerConfig{}, false
}
