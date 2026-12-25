package main

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

// Translucent fills read well over both the vibrant flyout and an opaque
// surface, in light and dark appearance.
var (
	fillSubtle  = s.LightDark(s.RGBA(0, 0, 0, 0.05), s.RGBA(255, 255, 255, 0.07))
	fillHover   = s.LightDark(s.RGBA(0, 0, 0, 0.07), s.RGBA(255, 255, 255, 0.10))
	fillPressed = s.LightDark(s.RGBA(0, 0, 0, 0.11), s.RGBA(255, 255, 255, 0.14))
	hairline    = s.LightDark(s.RGBA(0, 0, 0, 0.08), s.RGBA(255, 255, 255, 0.09))
	segActive   = s.LightDark(s.RGB(255, 255, 255), s.RGBA(255, 255, 255, 0.18))
	selectedBg  = s.LightDark(s.RGBA(0x0a, 0x84, 0xff, 0.14), s.RGBA(0x0a, 0x84, 0xff, 0.28))
	selectedFg  = s.LightDark(s.RGB(0x00, 0x66, 0xd6), s.RGB(0x64, 0xb0, 0xff))
)

var (
	pressable = s.Of(
		s.Cursor(s.CursorPointer),
		s.Hover(s.Background(fillHover)),
		s.Pressed(s.Background(fillPressed)),
	)

	segTrack = s.Of(s.Gap(2), s.Padding(2), s.Radius(8), s.Background(fillSubtle))
	segItem  = s.Of(
		s.Grow(1),
		s.Justify(s.Center),
		s.Align(s.Center),
		s.PaddingX(10),
		s.PaddingY(3),
		s.Radius(6),
		s.FontSize(12),
		s.FontWeight(s.Medium),
		secondary,
		s.Cursor(s.CursorPointer),
		s.Hover(s.TextColor(s.Palette.Text)),
		s.Checked(
			s.Background(segActive),
			s.TextColor(s.Palette.Text),
			s.Shadow(s.BoxShadow{Y: 1, Blur: 2, Color: s.RGBA(0, 0, 0, 0.14)}),
		),
	)

	tabItem = s.Of(
		s.PaddingX(8),
		s.PaddingY(3),
		s.Radius(6),
		s.FontSize(12),
		s.FontWeight(s.Medium),
		secondary,
		pressable,
		s.Checked(s.Background(fillSubtle), s.TextColor(s.Palette.Text)),
	)

	chipStyle = s.Of(
		s.Gap(5),
		s.Align(s.Center),
		s.PaddingX(10),
		s.PaddingY(4),
		s.Radius(999),
		s.FontSize(12),
		s.FontWeight(s.Medium),
		s.Background(fillSubtle),
		pressable,
		s.Checked(s.Background(selectedBg), s.TextColor(selectedFg)),
	)

	iconButtonStyle = s.Of(s.Width(26), s.Height(26), s.Radius(6), secondary, pressable)

	primaryButtonStyle = s.Of(
		s.PaddingX(14),
		s.PaddingY(5),
		s.Radius(7),
		s.FontWeight(s.Medium),
		s.Background(s.Palette.Accent),
		s.TextColor(s.Palette.AccentText),
		s.Cursor(s.CursorPointer),
		s.Hover(s.Background(s.Palette.AccentHover)),
		s.Pressed(s.Background(s.Palette.AccentPressed)),
		s.Disabled(s.Opacity(0.5)),
	)

	switchTrack   = s.Of(s.Width(28), s.Height(16), s.Padding(2), s.Radius(999), s.Align(s.Center), s.Background(fillPressed))
	switchTrackOn = s.Of(s.Justify(s.End), s.Background(okGreen))
	switchKnob    = s.Of(s.Width(12), s.Height(12), s.Radius(999), s.Background(s.RGB(255, 255, 255)),
		s.Shadow(s.BoxShadow{Y: 1, Blur: 2, Color: s.RGBA(0, 0, 0, 0.25)}))

	fieldStyle = s.Of(s.Width(s.Fill), s.Radius(7), s.BorderWidth(0), s.Background(fillSubtle))

	refreshIcon = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M21 12a9 9 0 1 1-9-9c2.52 0 4.93 1 6.74 2.74L21 8"/><path d="M21 3v5h-5"/></svg>`))
	powerIcon   = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M12 2v10"/><path d="M18.4 6.6a9 9 0 1 1-12.77.04"/></svg>`))
)

// segmented is a pill-track segmented control choosing an index of opts.
func segmented(sel *ui.Signal[int], label string, opts ...string) ui.Element {
	seg := ui.SegmentedBase(sel)
	return seg.Group.Label(label).Style(segTrack).Children(func() {
		for _, o := range opts {
			seg.Segment().Style(segItem).Children(func() { ui.Text(o) })
		}
	})
}

// textTabs is a lighter segmented control for switching a section's content.
func textTabs(sel *ui.Signal[int], label string, opts ...string) ui.Element {
	seg := ui.SegmentedBase(sel)
	return seg.Group.Label(label).Style(s.Gap(2)).Children(func() {
		for _, o := range opts {
			seg.Segment().Style(tabItem).Children(func() { ui.Text(o) })
		}
	})
}

func iconButton(icon *ui.SVG, label string, onClick func()) ui.Element {
	return ui.ButtonBase().Label(label).Tooltip(label).OnClick(onClick).Style(iconButtonStyle).Children(func() {
		ui.Icon(icon).Style(s.Width(14), s.Height(14))
	})
}

func primaryButton(label func() string, disabled *ui.Signal[bool], onClick func()) ui.Element {
	return ui.ButtonBase().Label(label).Disabled(disabled).OnClick(onClick).Style(primaryButtonStyle).Children(func() {
		ui.Text(label)
	})
}

// toggle is a compact switch with its label beside it.
func toggle(on *ui.Signal[bool], label string) ui.Element {
	return ui.SwitchBase(on).Label(label).Style(s.Gap(7), s.Align(s.Center), s.Cursor(s.CursorPointer)).Children(func() {
		ui.Row().Style(switchTrack, s.When(on.Get, switchTrackOn)).Children(func() {
			ui.Box().Style(switchKnob)
		})
		ui.Text(label).Style(s.FontSize(12), secondary)
	})
}

func separator() {
	ui.Box().Style(s.Height(1), s.Width(s.Fill), s.Background(hairline))
}
