package main

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func TestDisplayNameAndFormatting(t *testing.T) {
	if got := displayName("unknown"); got != "Unknown" {
		t.Errorf("displayName(unknown) = %q", got)
	}
	if got := displayName("source:192.168.1.2"); got != "Source 192.168.1.2" {
		t.Errorf("displayName(source:...) = %q", got)
	}
	if got := displayName("DIRECT"); got != "DIRECT" {
		t.Errorf("displayName(DIRECT) = %q", got)
	}
	if got := fmtInt(1234567); got != "1,234,567" {
		t.Errorf("fmtInt(1234567) = %q", got)
	}
	if got := fmtInt(42); got != "42" {
		t.Errorf("fmtInt(42) = %q", got)
	}
}

func TestHeadlessPanelRenderStates(t *testing.T) {
	now := time.Now()
	snap := snapshot{
		LastOKAt: now,
		Today: period{
			Up:       120_000_000,
			Down:     1_450_000_000,
			Requests: 12345,
			Proxy:    1_200_000_000,
			Direct:   370_000_000,
			Series:   make([]slot, 24),
			Policy: []item{
				{Name: "HK-01", Up: 80_000_000, Down: 900_000_000, Requests: 8200},
				{Name: "DIRECT", Up: 30_000_000, Down: 340_000_000, Requests: 3100},
				{Name: "unknown", Up: 10_000_000, Down: 210_000_000, Requests: 1045},
			},
			Host:    []item{{Name: "github.com", Up: 50_000_000, Down: 400_000_000, Requests: 5200}},
			Process: []item{{Name: "source:192.168.64.3", Up: 5_000_000, Down: 50_000_000, Requests: 400}},
		},
	}
	snap.Today.Series[9] = slot{Proxy: 450_000_000, Direct: 120_000_000}
	snap.Today.Series[14] = slot{Proxy: 750_000_000, Direct: 250_000_000}

	assertRender := func(name string, view func()) {
		img := ui.Render(view, panelWidth, panelHeight, 2)
		if img == nil || img.Bounds().Dx() == 0 {
			t.Fatalf("render %s produced empty image", name)
		}
	}

	// Main view with local, offline peer, and collector interruption banner.
	ms := multiSnapshot{
		All:   &snap,
		Local: deviceSnapshot{Name: localDevice, Snapshot: &snap},
		Peers: []deviceSnapshot{{Name: "win-pc", Error: errors.New("connection refused")}},
	}
	st := &collectorStatus{}
	st.recordErr(errors.New("controller: 503"), now)
	a := &trayApp{
		cfg: config{
			Controller: "http://127.0.0.1:9090",
			Peers:      []peerConfig{{Name: "win-pc", URL: "http://192.168.1.20:9091", Token: "t"}},
		},
		st:          st,
		cachedSnap:  &ms,
		openAtLogin: func() bool { return true },
	}
	assertRender("main", func() { a.panelView(context.Background(), false) })

	// First-run setup view.
	aMissing := &trayApp{
		cfgPath:     "/Users/alex/.config/trafficbar/config.toml",
		cfgErr:      os.ErrNotExist,
		st:          &collectorStatus{},
		openAtLogin: func() bool { return false },
	}
	assertRender("setup", func() { aMissing.panelView(context.Background(), false) })

	// Detail view.
	d := detail{
		Up:       80_000_000,
		Down:     900_000_000,
		Requests: 8200,
		Breakdowns: []breakdown{
			{Group: "host", Items: []item{{Name: "github.com", Up: 50_000_000, Down: 400_000_000, Requests: 5200}}},
			{Group: "process", Items: []item{
				{Name: "unknown", Up: 20_000_000, Down: 300_000_000, Requests: 2000},
				{Name: "source:192.168.64.3", Up: 10_000_000, Down: 200_000_000, Requests: 1000},
			}},
		},
	}
	assertRender("detail", func() {
		c := ui.Current()
		c.Root().Style(s.Background(s.Palette.Surface))
		ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.FontSize(13)).Children(func() {
			detailHeader("HK-01", func() {})
			ui.Divider()
			ui.ScrollView().Style(s.Grow(1)).Children(func() {
				ui.Column().Style(s.Padding(12), s.Gap(12)).Children(func() {
					detailBody(d)
				})
			})
		})
	})
}
