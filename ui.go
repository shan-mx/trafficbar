package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/chart"

	"github.com/shan-mx/trafficbar/locales"
)

const (
	panelWidth         = 380
	panelHeight        = 700
	inset              = 18 // panel content inset
	panelRefreshPeriod = 30 * time.Second
)

const defaultController = "http://127.0.0.1:9090"

var (
	proxyColor  = s.RGB(0x0a, 0x84, 0xff)
	directColor = s.RGB(0xc8, 0x3c, 0xdc)
	okGreen     = s.RGB(0x34, 0xc7, 0x59)
	errRed      = s.RGB(0xff, 0x3b, 0x30)
	offlineGray = s.RGB(0x8e, 0x8e, 0x93)

	chevronRight = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.5" stroke-linecap="round" stroke-linejoin="round"><path d="m9 18 6-6-6-6"/></svg>`))
	chevronLeft  = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.5" stroke-linecap="round" stroke-linejoin="round"><path d="m15 18-6-6 6-6"/></svg>`))

	secondary = s.TextColor(s.Palette.TextMuted)
	tertiary  = s.TextColor(s.Palette.TextMuted.Alpha(0.55))
	caption   = s.Of(s.FontSize(11), secondary)
	tabular   = s.FontFeatures("tnum")
)

var periodKeys = []string{"today", "month", "last_month"}

type detailTarget struct {
	device     string
	periodName string
	group      string
	name       string
}

type detailState struct {
	target  *detailTarget
	loading bool
	data    *detail
	err     string
}

type trayApp struct {
	ctx    context.Context
	cancel context.CancelFunc

	cfgPath string
	cfg     config
	cfgErr  error
	dbErr   error

	rwDB        *sql.DB
	roDB        *sql.DB
	st          *collectorStatus
	collectDone chan struct{}
	client      *peerClient

	peerSrv    *http.Server
	peerSrvErr error

	// Main-thread-only UI state.
	cachedSnap  *multiSnapshot
	tray        *mygo.Tray
	panel       *mygo.Window
	openAtLogin func() bool
}

func runApp() {
	ctx, cancel := context.WithCancel(context.Background())
	a := &trayApp{
		ctx:         ctx,
		cancel:      cancel,
		cfgPath:     configPath(),
		st:          &collectorStatus{},
		client:      newPeerClient(),
		openAtLogin: mygo.App.OpenAtLogin,
	}

	cfg, err := loadConfig(a.cfgPath)
	if err != nil {
		a.cfgErr = err
	} else {
		a.cfg = cfg
	}

	path := dbPath()
	rwDB, err := openDB(path)
	if err != nil {
		a.dbErr = err
	} else {
		a.rwDB = rwDB
		roDB, roErr := openReadOnlyDB(path)
		if roErr != nil {
			a.dbErr = roErr
		} else {
			a.roDB = roDB
		}
	}

	if a.cfgErr == nil && a.dbErr == nil {
		a.startCollector()
	}

	mygo.App.SetName("trafficbar")
	mygo.App.SetActivationPolicy(mygo.ActivationPolicyAccessory)
	mygo.App.OnWindowAllClosed(func() {})
	mygo.App.WhenReady(a.ready)
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}

// startCollector starts recording with a.cfg; it requires a valid config and DB.
func (a *trayApp) startCollector() {
	done := make(chan struct{})
	a.collectDone = done
	cfg := a.cfg
	go func() {
		defer close(done)
		collectLoop(a.ctx, cfg, a.rwDB, a.st)
	}()
	if cfg.Listen != "" {
		a.startPeerServer()
	}
}

// finishSetup applies the config saved by first-run setup. Main thread only.
func (a *trayApp) finishSetup(cfg config) {
	a.cfg, a.cfgErr = cfg, nil
	if a.dbErr == nil {
		a.startCollector()
	}
}

func (a *trayApp) startPeerServer() {
	srv, err := newPeerServer(a.cfg.Listen, a.roDB, a.cfg.Token)
	if err != nil {
		a.peerSrvErr = err
		return
	}
	ln, err := net.Listen("tcp", a.cfg.Listen)
	if err != nil {
		a.peerSrvErr = err
		return
	}
	a.peerSrv = srv
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Println("peer http server:", err)
		}
	}()
}

func (a *trayApp) shutdown() {
	a.cancel()
	if a.peerSrv != nil {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = a.peerSrv.Shutdown(shutCtx)
		shutCancel()
	}
	if a.collectDone != nil {
		select {
		case <-a.collectDone:
		case <-time.After(3 * time.Second):
		}
	}
	if a.roDB != nil {
		_ = a.roDB.Close()
	}
	if a.rwDB != nil {
		_ = a.rwDB.Close()
	}
	if a.tray != nil {
		a.tray.Destroy()
	}
}

func (a *trayApp) ready() {
	var err error
	a.tray, err = mygo.NewTray(mygo.TrayOptions{
		Icon:           trayIcon(),
		IconIsTemplate: runtime.GOOS == "darwin",
		ToolTip:        "trafficbar",
	})
	if err != nil {
		log.Fatal("tray: ", err)
	}

	if runtime.GOOS == "linux" {
		a.tray.SetMenu(a.trayMenu())
	} else {
		a.tray.OnClick(a.toggle)
		a.tray.OnRightClick(func() {
			if a.panel != nil {
				a.panel.Close()
			}
			a.tray.SetMenu(a.trayMenu())
			defer a.tray.SetMenu(nil)
			a.tray.PopUpMenu()
		})
	}

	mygo.App.OnWillQuit(func(*mygo.QuitEvent) { a.shutdown() })
	if errors.Is(a.cfgErr, os.ErrNotExist) {
		a.toggle()
	}
}

// trayMenu builds the right-click menu in the current language.
func (a *trayApp) trayMenu() *mygo.Menu {
	return mygo.NewMenu([]*mygo.MenuItem{
		{Label: locales.MenuOpenPanel(), Click: func(*mygo.MenuItem, *mygo.Window) { a.toggle() }},
		{
			Label:   locales.OpenAtLogin(),
			Type:    mygo.MenuItemCheckbox,
			Checked: a.openAtLogin(),
			Click: func(it *mygo.MenuItem, _ *mygo.Window) {
				if err := mygo.App.SetOpenAtLogin(it.IsChecked()); err != nil {
					log.Println("open at login:", err)
					it.SetChecked(!it.IsChecked())
				}
			},
		},
		mygo.Separator(),
		{Label: locales.Quit(), Role: mygo.RoleQuit},
	})
}

func (a *trayApp) toggle() {
	if a.panel != nil {
		a.panel.Close()
		return
	}
	panelCtx, panelCancel := context.WithCancel(a.ctx)
	a.panel = mygo.NewFlyout(mygo.FlyoutOptions{
		Tray:      a.tray,
		Placement: mygo.PlacementBottom,
		Gap:       4,
		Width:     panelWidth,
		Height:    panelHeight,
		Focusable: true,
		Shadow:    true,
		Popover:   true,
		Content:   ui.View(func() { a.panelView(panelCtx, true) }),
	})
	a.panel.OnClosed(func() {
		panelCancel()
		a.panel = nil
	})
}

func panelContainerStyle(vibrant bool) s.Attr {
	base := s.Of(s.Width(s.Fill), s.Height(s.Fill), s.FontSize(13))
	switch {
	case vibrant:
		return base
	case runtime.GOOS == "windows":
		return s.Of(base, s.Background(s.Palette.Surface))
	default:
		return s.Of(base, s.Background(s.Palette.Surface), s.Radius(10), s.BorderWidth(1), s.BorderColor(s.Palette.Border))
	}
}

func (a *trayApp) panelView(panelCtx context.Context, asyncRefresh bool) {
	c := ui.Current()
	c.Root().Style(s.Background(s.Transparent))
	vibrant := c.Vibrancy()

	defaultDev := localDevice
	if len(a.cfg.Peers) > 0 {
		defaultDev = allDevices
	}
	selectedDev := ui.NewSignal(defaultDev)
	periodIdx := ui.NewSignal(0)
	groupIdx := ui.NewSignal(0)

	initialData := multiSnapshot{Local: deviceSnapshot{Name: localDevice}}
	if a.cachedSnap != nil {
		initialData = *a.cachedSnap
	}

	dataSig := ui.NewSignalFunc(initialData, func(_, _ multiSnapshot) bool { return false })
	statusSig := ui.NewSignalFunc(a.st.get(), func(_, _ statusSnapshot) bool { return false })
	refreshingSig := ui.NewSignal(false)
	detailSig := ui.NewSignalFunc(detailState{}, func(_, _ detailState) bool { return false })

	setupSig := ui.NewSignal(errors.Is(a.cfgErr, os.ErrNotExist))
	controllerSig := ui.NewSignal(defaultController)
	secretSig := ui.NewSignal("")
	setupErrSig := ui.NewSignal("")
	connectingSig := ui.NewSignal(false)

	initialLogin := a.openAtLogin != nil && a.openAtLogin()
	loginSig := ui.NewSignal(initialLogin)
	loginErrSig := ui.NewSignal("")
	lastAppliedLogin := initialLogin
	ui.Watch(func() bool { return loginSig.Get() }, func(v, _ bool) {
		if v == lastAppliedLogin {
			return
		}
		if err := mygo.App.SetOpenAtLogin(v); err != nil {
			loginErrSig.Set(locales.OpenAtLoginFailed(err.Error()))
			loginSig.Set(lastAppliedLogin)
			return
		}
		lastAppliedLogin = v
		loginErrSig.Set("")
	})

	refreshSeq := 0
	refreshSnapshots := func() {
		if a.cfgErr != nil || a.dbErr != nil || a.roDB == nil {
			return
		}
		refreshSeq++
		seq := refreshSeq
		refreshingSig.Set(true)
		go func() {
			ms := fetchAllSnapshots(panelCtx, a.roDB, a.cfg.Peers, a.client)
			stSnap := a.st.get()
			c.Post(func() {
				if panelCtx.Err() != nil || seq != refreshSeq {
					return
				}
				a.cachedSnap = &ms
				dataSig.Set(ms)
				statusSig.Set(stSnap)
				refreshingSig.Set(false)
			})
		}()
	}

	loadDetail := func(target detailTarget) {
		tCopy := target
		detailSig.Set(detailState{target: &tCopy, loading: true})
		go func() {
			d, err := fetchMultiDetail(panelCtx, a.roDB, a.cfg.Peers, a.client,
				target.device, target.periodName, target.group, target.name)
			c.Post(func() {
				if panelCtx.Err() != nil {
					return
				}
				cur := detailSig.Peek()
				if cur.target == nil || *cur.target != target {
					return
				}
				if err != nil {
					detailSig.Set(detailState{target: &tCopy, err: err.Error()})
					return
				}
				dCopy := d
				detailSig.Set(detailState{target: &tCopy, data: &dCopy})
			})
		}()
	}

	// connect verifies the entered controller, saves it as config.toml, and
	// starts collecting.
	connect := func() {
		if connectingSig.Peek() {
			return
		}
		cfg := config{Controller: strings.TrimSpace(controllerSig.Peek()), Secret: secretSig.Peek()}
		if cfg.Controller != "" && !strings.Contains(cfg.Controller, "://") {
			cfg.Controller = "http://" + cfg.Controller
		}
		if err := validateConfig(&cfg); err != nil {
			setupErrSig.Set(locales.SetupAddressRequired())
			return
		}
		connectingSig.Set(true)
		setupErrSig.Set("")
		go func() {
			var msg string
			if err := checkController(panelCtx, cfg); err != nil {
				msg = controllerErrorMessage(err)
			} else if err := writeInitialConfig(a.cfgPath, cfg); err != nil {
				msg = locales.SetupSaveFailed(err.Error())
			} else {
				mygo.RunOnMain(func() { a.finishSetup(cfg) })
			}
			c.Post(func() {
				if panelCtx.Err() != nil {
					return
				}
				connectingSig.Set(false)
				if msg != "" {
					setupErrSig.Set(msg)
					return
				}
				setupSig.Set(false)
				refreshSnapshots()
			})
		}()
	}

	if asyncRefresh {
		refreshSnapshots()
		go func() {
			ticker := time.NewTicker(panelRefreshPeriod)
			defer ticker.Stop()
			for {
				select {
				case <-panelCtx.Done():
					return
				case <-ticker.C:
					c.Post(func() {
						if panelCtx.Err() != nil {
							return
						}
						refreshSnapshots()
					})
				}
			}
		}()
	}

	ui.Column().Style(s.Dynamic(func() s.Attr { return panelContainerStyle(vibrant.Get()) })).Children(func() {
		ui.Dynamic(func() {
			needsSetup := setupSig.Get()
			ds := detailSig.Get()
			if ds.target != nil {
				detailHeader(ds.target.name, func() { detailSig.Set(detailState{}) })
				separator()
				ui.ScrollView().Style(s.Grow(1)).Children(func() {
					ui.Column().Style(s.Padding(inset), s.Gap(20)).Children(func() {
						switch {
						case ds.loading:
							ui.Text(locales.Loading).Style(secondary)
						case ds.err != "":
							errorBanner(locales.LoadFailed(ds.err))
						case ds.data != nil:
							detailBody(*ds.data)
						}
					})
				})
				return
			}

			if a.cfgErr == nil && a.dbErr == nil {
				ui.Column().Style(s.PaddingX(inset), s.PaddingTop(inset), s.PaddingBottom(14), s.Gap(12)).Children(func() {
					ui.Dynamic(func() {
						ms := dataSig.Get()
						stSnap := statusSig.Get()
						localDot := localDotColor(ms.Local, stSnap)
						if len(a.cfg.Peers) == 0 {
							return
						}
						ui.Row().Style(s.Gap(6), s.Wrap(true)).Children(func() {
							deviceChip(selectedDev, allDevices, locales.DeviceAll(), nil)
							deviceChip(selectedDev, localDevice, locales.DeviceLocal(), &localDot)
							for _, p := range a.cfg.Peers {
								dot := peerDotColor(findDeviceSnapshot(ms.Peers, p.Name))
								deviceChip(selectedDev, p.Name, p.Name, &dot)
							}
						})
					})
					segmented(periodIdx, locales.PeriodLabel(), locales.PeriodToday(), locales.PeriodMonth(), locales.PeriodLastMonth())
				})
			}

			ui.ScrollView().Style(s.Grow(1)).Children(func() {
				topPad := inset
				if a.cfgErr == nil && a.dbErr == nil {
					topPad = 6 // directly under the period header
				}
				ui.Column().Style(s.PaddingX(inset), s.PaddingTop(topPad), s.PaddingBottom(inset), s.Gap(22)).Children(func() {
					ui.Dynamic(func() {
						if msg := loginErrSig.Get(); msg != "" {
							errorBanner(msg)
						}
					})
					if needsSetup {
						setupForm(controllerSig, secretSig, setupErrSig, connectingSig, connect)
						return
					}
					if a.cfgErr != nil {
						errorBanner(locales.ConfigError(a.cfgErr.Error()))
						return
					}
					if a.dbErr != nil {
						errorBanner(locales.DatabaseError(a.dbErr.Error()))
						return
					}
					ui.Dynamic(func() {
						if a.peerSrvErr != nil {
							errorBanner(locales.PeerServerFailed(a.peerSrvErr.Error()))
						}
						ms := dataSig.Get()
						stSnap := statusSig.Get()
						dev := selectedDev.Get()
						pIdx := periodIdx.Get()
						gIdx := groupIdx.Get()

						if (dev == localDevice || dev == allDevices) && stSnap.Err != nil {
							at := stSnap.ErrAt.Local().Format("15:04:05")
							msg := locales.CollectorStopped(at, stSnap.Err.Error())
							if lastOK := effectiveLastOK(ms.Local.Snapshot, stSnap); !lastOK.IsZero() {
								msg = locales.CollectorStoppedLastOK(at, stSnap.Err.Error(), lastOK.Local().Format("15:04:05"))
							}
							errorBanner(msg)
						}

						var snap *snapshot
						switch dev {
						case allDevices:
							for _, ps := range ms.Peers {
								if ps.Error != nil {
									errorBanner(locales.PeerUnreachable(ps.Name, ps.Error.Error()))
								}
							}
							if ms.Local.Error != nil {
								errorBanner(locales.LocalReadFailed(ms.Local.Error.Error()))
							}
							snap = ms.All
						case localDevice:
							if ms.Local.Error != nil {
								errorBanner(locales.LocalReadFailed(ms.Local.Error.Error()))
								return
							}
							snap = ms.Local.Snapshot
						default:
							ps := findDeviceSnapshot(ms.Peers, dev)
							if ps.Error != nil {
								errorBanner(locales.PeerUnreachable(ps.Name, ps.Error.Error()))
								return
							}
							snap = ps.Snapshot
						}
						if snap == nil {
							if refreshingSig.Get() {
								ui.Text(locales.Loading).Style(secondary)
							}
							return
						}

						p := []period{snap.Today, snap.Month, snap.LastMonth}[pIdx]
						items := [][]item{p.Policy, p.Host, p.Process}[gIdx]
						periodView(p, items, pIdx == 0, groupIdx, func(name string) {
							loadDetail(detailTarget{
								device:     dev,
								periodName: periodKeys[pIdx],
								group:      groups[gIdx],
								name:       name,
							})
						})
					})
				})
			})
		})

		separator()
		ui.Row().Style(s.PaddingX(inset), s.PaddingY(10), s.Gap(4), s.Align(s.Center)).Children(func() {
			toggle(loginSig, locales.OpenAtLogin())
			ui.Spacer()
			ui.Dynamic(func() {
				if setupSig.Get() {
					return
				}
				iconButton(refreshIcon, locales.Refresh(), func() {
					refreshSnapshots()
					if cur := detailSig.Peek(); cur.target != nil {
						loadDetail(*cur.target)
					}
				})
			})
			iconButton(powerIcon, locales.Quit(), mygo.App.Quit)
		})
	})
}

func setupForm(controller, secret *ui.Signal[string], errMsg *ui.Signal[string], connecting *ui.Signal[bool], connect func()) {
	ui.Column().Style(s.Gap(14)).Children(func() {
		ui.Text(locales.SetupTitle).Style(s.FontSize(15), s.FontWeight(s.Bold))
		ui.Text(locales.SetupHint).Style(secondary)
		ui.Column().Style(s.Gap(6)).Children(func() {
			ui.Text(locales.SetupAddress).Style(caption)
			ui.TextInput(controller).Placeholder(defaultController).OnSubmit(connect).
				Label(locales.SetupAddress).Style(fieldStyle)
		})
		ui.Column().Style(s.Gap(6)).Children(func() {
			ui.Text(locales.SetupSecret).Style(caption)
			ui.TextInput(secret).Password(true).Placeholder(locales.SetupSecretPlaceholder).OnSubmit(connect).
				Label(locales.SetupSecret).AutoFocus().Style(fieldStyle)
		})
		ui.Dynamic(func() {
			if msg := errMsg.Get(); msg != "" {
				errorBanner(msg)
			}
		})
		ui.Row().Children(func() {
			ui.Spacer()
			primaryButton(func() string {
				if connecting.Get() {
					return locales.SetupConnecting()
				}
				return locales.SetupConnect()
			}, connecting, connect)
		})
	})
}

func controllerErrorMessage(err error) string {
	if errors.Is(err, errControllerUnauthorized) {
		return locales.SetupWrongSecret()
	}
	return locales.SetupConnectFailed(err.Error())
}

func errorBanner(msg string) {
	ui.Box().Style(
		s.PaddingX(10),
		s.PaddingY(8),
		s.Radius(8),
		s.Background(s.RGBA(0xff, 0x3b, 0x30, 0.12)),
	).Children(func() {
		ui.Text(msg).Style(s.FontSize(12), s.TextColor(errRed))
	})
}

func detailHeader(rawName string, onBack func()) {
	ui.Row().Style(s.PaddingX(12), s.PaddingY(12), s.Gap(6), s.Align(s.Center)).Children(func() {
		iconButton(chevronLeft, locales.Back(), onBack)
		ui.Text(displayName(rawName)).Style(s.FontSize(14), s.FontWeight(s.Semibold), s.SingleLine(true), s.Grow(1), s.Shrink(1))
	})
}

func detailBody(d detail) {
	ui.Column().Children(func() {
		field(locales.StatTotal(), fmtBytes(d.Up+d.Down))
		separator()
		field(locales.StatDownload(), fmtBytes(d.Down))
		separator()
		field(locales.StatUpload(), fmtBytes(d.Up))
		separator()
		field(locales.StatRequests(), fmtInt(d.Requests))
	})
	for _, bd := range d.Breakdowns {
		ui.Column().Style(s.Gap(4)).Children(func() {
			ui.Text(groupHeading(bd.Group)).Style(s.FontSize(12), secondary)
			if len(bd.Items) == 0 {
				ui.Text(locales.NoData).Style(caption)
				return
			}
			itemList(d.Up, d.Down, d.Requests, bd.Items, nil)
		})
	}
}

func field(label, val string) {
	ui.Row().Style(s.PaddingY(8)).Children(func() {
		ui.Text(label)
		ui.Spacer()
		ui.Text(val).Style(secondary, tabular)
	})
}

func deviceChip(sel *ui.Signal[string], key, label string, dot *s.Color) {
	ui.ButtonBase().Label(label).Style(chipStyle).
		Checked(func() bool { return sel.Get() == key }).
		OnClick(func() { sel.Set(key) }).Children(func() {
		if dot != nil {
			ui.Box().Style(s.Width(6), s.Height(6), s.Radius(3), s.Background(*dot))
		}
		ui.Text(label)
	})
}

func periodView(p period, items []item, hourly bool, groupIdx *ui.Signal[int], onSelect func(name string)) {
	ui.Column().Style(s.Gap(6)).Children(func() {
		ui.Row().Style(s.Align(s.Baseline)).Children(func() {
			ui.Text(fmtBytes(p.Up+p.Down)).Style(s.FontSize(28), s.FontWeight(s.Semibold), s.LetterSpacing(-0.5), tabular)
			ui.Spacer()
			ui.Text("↓"+fmtBytes(p.Down)+"  ↑"+fmtBytes(p.Up)).Style(s.FontSize(12), secondary, tabular)
		})
		ui.Row().Style(s.Gap(12), s.FontSize(12), secondary).Children(func() {
			legendDot(proxyColor, locales.LegendProxy(fmtBytes(p.Proxy)))
			legendDot(directColor, locales.LegendDirect(fmtBytes(p.Direct)))
		})
	})
	seriesChart(p.Series, hourly)
	ui.Column().Style(s.Gap(8)).Children(func() {
		textTabs(groupIdx, locales.GroupLabel(), locales.GroupPolicy(), locales.GroupHost(), locales.GroupProcess()).Style(s.MarginLeft(-8))
		itemList(p.Up, p.Down, p.Requests, items, onSelect)
	})
}

func legendDot(c s.Color, text string) {
	ui.Row().Style(s.Gap(4), s.Align(s.Center)).Children(func() {
		ui.Box().Style(s.Width(7), s.Height(7), s.Radius(4), s.Background(c))
		ui.Text(text)
	})
}

// niceTop rounds hi up to 1, 2 or 5 times a power of ten in decimal units.
func niceTop(hi float64) float64 {
	if hi <= 0 {
		return 1000
	}
	unit := math.Pow(1000, math.Floor(math.Log10(hi)/3))
	v := hi / unit
	for _, m := range []float64{1, 2, 5, 10, 20, 50, 100, 200, 500, 1000} {
		if m >= v {
			return m * unit
		}
	}
	return 1000 * unit
}

func seriesChart(series []slot, hourly bool) {
	if len(series) == 0 {
		return
	}
	labels := make([]string, len(series))
	var hi float64
	for i, v := range series {
		labels[i] = fmt.Sprint(i)
		hi = max(hi, float64(v.Proxy+v.Direct))
	}
	top := niceTop(hi)
	x := chart.NewBand(labels...).Padding(0.3, 0.1)
	y := chart.NewLinear(0, top)
	right := []chart.Tick{
		{Value: 0, At: 0, Label: "0 B"},
		{Value: top, At: 1, Label: fmtBytes(int64(top))},
	}
	marks := []int{0, 6, 12, 18}
	if !hourly {
		marks = []int{0, 7, 14, 21, 28}
	}
	var bottom []chart.Tick
	for _, i := range marks {
		if i >= len(series) {
			continue
		}
		label := fmt.Sprint(i + 1)
		if hourly {
			label = fmt.Sprintf("%02d:00", i)
		}
		bottom = append(bottom, chart.Tick{Value: float64(i), At: x.At(i), Label: label})
	}
	chart.Plot(
		chart.Axes{
			Right:  right,
			Bottom: bottom,
			Gap:    6,
			Label:  func(_ chart.Side, t chart.Tick) { ui.Text(t.Label).Style(caption, tabular) },
		},
		func(area ui.Element) {
			area.Draw(func(pt *ui.Painter, r ui.Rect) {
				for _, t := range right {
					py := chart.Y(r, t.At)
					pt.Line(r.X, py, r.X+r.W, py, 1, hairline)
				}
			})
			for i, v := range series {
				d, p := float64(v.Direct), float64(v.Proxy)
				if p > 0 {
					chart.Rect(x.Band(i), y.Span(0, p)).Style(s.Background(proxyColor), s.Radius(2))
				}
				if d > 0 {
					chart.Rect(x.Band(i), y.Span(p, p+d)).Style(s.Background(directColor), s.Radius(2))
				}
			}
		},
	).Label(locales.ChartLabel).Style(s.Height(120))
}

func itemList(totalUp, totalDown, totalReqs int64, items []item, onSelect func(name string)) {
	rest := item{Name: locales.ItemOther(), Up: totalUp, Down: totalDown, Requests: totalReqs}
	chevron := onSelect != nil
	ui.Column().Style(s.MarginX(-8)).Children(func() {
		for i, it := range items {
			rest.Up -= it.Up
			rest.Down -= it.Down
			rest.Requests -= it.Requests
			var click func()
			if onSelect != nil {
				rawName := it.Name
				click = func() { onSelect(rawName) }
			}
			if i > 0 {
				rowSeparator()
			}
			itemRow(displayName(it.Name), it, click, chevron)
		}
		if rest.Up+rest.Down > 0 {
			if len(items) > 0 {
				rowSeparator()
			}
			itemRow(rest.Name, rest, nil, chevron)
		}
	})
}

// rowSeparator is a hairline aligned with row text inside a -8 margin list.
func rowSeparator() {
	ui.Box().Style(s.Height(1), s.MarginX(8), s.Background(hairline))
}

func itemRow(label string, it item, onClick func(), reserveChevron bool) {
	row := ui.Row().Style(s.Gap(8), s.Align(s.Center), s.PaddingX(8), s.PaddingY(8), s.Radius(6))
	if onClick != nil {
		row.Style(pressable).OnClick(onClick)
	}
	row.Children(func() {
		ui.Column().Style(s.Gap(3), s.Grow(1), s.Shrink(1)).Children(func() {
			ui.Text(label).Style(s.SingleLine(true))
			ui.Text(locales.RequestCount(int(it.Requests))).Style(caption)
		})
		ui.Column().Style(s.Gap(3), s.Align(s.End)).Children(func() {
			ui.Text(fmtBytes(it.Up + it.Down)).Style(tabular)
			ui.Text("↓"+fmtBytes(it.Down)+" ↑"+fmtBytes(it.Up)).Style(caption, tabular)
		})
		if reserveChevron {
			ui.Icon(chevronRight).Style(s.Width(9), s.Height(9), tertiary, s.When(onClick == nil, s.Opacity(0)))
		}
	})
}

func displayName(raw string) string {
	if raw == "unknown" {
		return locales.ItemUnknown()
	}
	if ip, ok := strings.CutPrefix(raw, "source:"); ok {
		return locales.ItemSource(ip)
	}
	return raw
}

func groupHeading(g string) string {
	switch g {
	case "policy":
		return locales.ByPolicy()
	case "host":
		return locales.ByHost()
	case "process":
		return locales.ByProcess()
	default:
		return g
	}
}

func effectiveLastOK(snap *snapshot, st statusSnapshot) time.Time {
	var t time.Time
	if snap != nil {
		t = snap.LastOKAt
	}
	if st.LastOK.After(t) {
		t = st.LastOK
	}
	return t
}

func localDotColor(local deviceSnapshot, st statusSnapshot) s.Color {
	if local.Error != nil || st.Err != nil {
		return errRed
	}
	lastOK := effectiveLastOK(local.Snapshot, st)
	if lastOK.IsZero() || time.Since(lastOK) > time.Minute {
		return errRed
	}
	return okGreen
}

func peerDotColor(ps deviceSnapshot) s.Color {
	if ps.Error != nil || ps.Snapshot == nil {
		return offlineGray
	}
	if ps.Snapshot.LastOKAt.IsZero() || time.Since(ps.Snapshot.LastOKAt) > time.Minute {
		return errRed
	}
	return okGreen
}

func findDeviceSnapshot(list []deviceSnapshot, name string) deviceSnapshot {
	for _, ps := range list {
		if ps.Name == name {
			return ps
		}
	}
	return deviceSnapshot{Name: name}
}

// fmtBytes formats bytes in decimal units (kB, MB, GB, TB).
func fmtBytes(n int64) string {
	if n < 0 {
		return "-" + fmtBytes(-n)
	}
	switch v := float64(n); {
	case n < 1000:
		return fmt.Sprintf("%d B", n)
	case v < 1e6:
		return fmt.Sprintf("%.0f kB", v/1e3)
	case v < 1e9:
		return fmt.Sprintf("%.1f MB", v/1e6)
	case v < 1e12:
		return fmt.Sprintf("%.2f GB", v/1e9)
	default:
		return fmt.Sprintf("%.2f TB", v/1e12)
	}
}

func fmtInt(n int64) string {
	neg := n < 0
	if neg {
		n = -n
	}
	raw := strconv.FormatInt(n, 10)
	if len(raw) <= 3 {
		if neg {
			return "-" + raw
		}
		return raw
	}
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	rem := len(raw) % 3
	if rem == 0 {
		rem = 3
	}
	b.WriteString(raw[:rem])
	for i := rem; i < len(raw); i += 3 {
		b.WriteByte(',')
		b.WriteString(raw[i : i+3])
	}
	return b.String()
}

func trayIcon() []byte {
	img := image.NewNRGBA(image.Rect(0, 0, 32, 32))
	ink := color.NRGBA{R: 10, G: 132, B: 255, A: 255}
	if runtime.GOOS == "darwin" {
		ink = color.NRGBA{A: 255}
	}
	for y := 4; y < 28; y++ {
		for x := 6; x < 13; x++ {
			if y > 12 {
				img.Set(x, y, ink)
			}
		}
		for x := 19; x < 26; x++ {
			img.Set(x, y, ink)
		}
	}
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
}
