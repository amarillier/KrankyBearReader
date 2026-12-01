package main

import (
	_ "embed"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/widget"
	"fyne.io/systray"

	"reader/internal/startup"
	"reader/internal/viewer"
)

// The version lives in the VERSION file (build/version.sh X.Y.Z).
//
//go:embed VERSION
var versionFile string

var appVersion = strings.TrimSpace(versionFile)

const (
	// appName    = "KrankyBear Reader"
	appAuthor = "Allan Marillier"
	appID     = "com.github.amarillier.KrankyBearReader"
)

var appName = "KrankyBear Reader"
var appCopyright = buildCopyrightNotice()

func buildCopyrightNotice() string {
	const startYear = 2026
	currentYear := time.Now().Year()
	if currentYear <= startYear {
		return "Copyright (c) Allan Marillier, 2026"
	}
	return fmt.Sprintf("Copyright (c) Allan Marillier, 2026-%d", currentYear)
}

func main() {
	langFlag := flag.String("lang", "", "UI language code (e.g. en, de); overrides the saved preference for this run")
	mesaFallbackFlag := flag.Bool(startup.MesaFallbackFlagName, false, "internal: relaunch flag for the Mesa3D OpenGL fallback (Windows only)")
	// Override the Mesa fallback's automatic rasterizer pick (see startup.chooseGalliumDriver): llvmpipe is the fast default,
	// softpipe the safe one. Accepted on every OS so one command line works everywhere; only acts on Windows.
	mesaCompatFlag := flag.Bool(startup.MesaCompatFlagName, false, "Windows only: force the Mesa software-OpenGL fallback's safe, slower softpipe rasterizer (use if the app hangs after the first frame on a VM with a conservative virtual CPU, e.g. Proxmox kvm64/qemu64)")
	mesaPerformanceFlag := flag.Bool(startup.MesaPerformanceFlagName, false, "Windows only: force the fast llvmpipe rasterizer even if this host's CPU looks like a conservative virtual CPU (only once you have confirmed it does not hang)")
	flag.Parse()

	// Windows only (no-op elsewhere): prefer real hardware OpenGL, falling
	// back to the bundled Mesa3D software renderer (relaunching once) only
	// if the hardware probe fails. Must run before app.NewWithID — GLFW
	// only supports one Init/Terminate cycle per process, shared with
	// Fyne's own driver (see internal/startup/opengl.go, and CLAUDE.md's
	// "Mesa3D OpenGL fallback" section).
	startup.EnsureWindowsOpenGLReady(*mesaFallbackFlag, *mesaCompatFlag, *mesaPerformanceFlag)

	a := app.NewWithID(appID)
	a.SetIcon(resourceKrankyBearReaderPng)
	setupI18n(a, *langFlag) // load message catalog + resolve UI language before building any UI
	loadTheme(a)

	win := a.NewWindow(appName)
	win.SetIcon(resourceKrankyBearReaderPng)
	win.Resize(mainWindowLaunchSize(a)) // restore previous size (size only - Fyne can't restore position)

	// The main window's close-intercept quits rather than hides (below), so
	// its "open" flag never flips false — Show All/Hide All only ever act on
	// it and whichever of About/Help/Release Notes are currently open too.
	mainManagedWindow := registerManagedWindow(win)
	mainManagedWindow.open = true
	registerBossKeyHideAll(win)

	manager := viewer.NewManager(win, a)
	win.SetContent(manager.Build())
	// The tab row's "+" button (next to its "…" all-tabs dropdown) opens the
	// quick File menu; see showQuickFileMenu.
	manager.SetCreateTabHandler(func() { showQuickFileMenu(win, manager) })
	win.SetMainMenu(buildMenu(a, win, manager))
	setupSystemTray(a, win, manager)

	// Drag-and-drop a file onto the window opens it as a new tab — no
	// extension filtering, DetectFormat handles anything (falling back to a
	// hex view for the truly unrecognized).
	win.SetOnDropped(func(_ fyne.Position, uris []fyne.URI) {
		for _, u := range uris {
			if u == nil {
				continue
			}
			if err := manager.OpenFile(u.Path()); err != nil {
				dialog.ShowError(fmt.Errorf("failed to open %s: %w", filepath.Base(u.Path()), err), win)
			}
		}
	})

	// Closing the window quits the app. Deferred via fyne.Do so quit() runs on a
	// clean loop iteration outside whatever callback triggered it — quitting
	// directly from inside a menu-item click or close-intercept callback can hang
	// on Windows (see CLAUDE.md "Quitting cleanly").
	win.SetCloseIntercept(func() { fyne.Do(func() { quitApp(a, win, manager) }) })

	checkForUpdatesAuto(a) // quiet, once-per-day check; dialog only if an update exists

	// Command-line/drag-launched files take precedence over the startup
	// preference — reopening last session's tabs on top of an explicit
	// "open this file" launch would be surprising, not helpful.
	if len(os.Args) == 1 {
		openStartupFiles(a, manager)
	}
	for _, path := range os.Args[1:] {
		if err := manager.OpenFile(path); err != nil {
			dialog.ShowError(fmt.Errorf("failed to open %s: %w", filepath.Base(path), err), win)
		}
	}

	win.ShowAndRun()
}

// ── Window geometry ──────────────────────────────────────────────────────────
// Fyne has no cross-platform window position/display restore, so only size is
// persisted (see CLAUDE.md "Window size persistence").

const (
	prefWinWidth  = "mainWindowWidth"
	prefWinHeight = "mainWindowHeight"
	minWinWidth   = 400
	minWinHeight  = 300
	maxWinDim     = 8000
	defaultWinW   = 900
	defaultWinH   = 650
)

func mainWindowLaunchSize(a fyne.App) fyne.Size {
	w := a.Preferences().FloatWithFallback(prefWinWidth, defaultWinW)
	h := a.Preferences().FloatWithFallback(prefWinHeight, defaultWinH)
	if w < minWinWidth || w > maxWinDim {
		w = defaultWinW
	}
	if h < minWinHeight || h > maxWinDim {
		h = defaultWinH
	}
	return fyne.NewSize(float32(w), float32(h))
}

func saveMainWindowGeometry(a fyne.App, win fyne.Window) {
	size := win.Canvas().Size()
	a.Preferences().SetFloat(prefWinWidth, float64(size.Width))
	a.Preferences().SetFloat(prefWinHeight, float64(size.Height))
}

// quitApp does teardown in the order CLAUDE.md calls out: stop background work
// first (none yet in this bare template — add tickers/players above this call
// as the app grows), then persist geometry and the open-files snapshot (for
// the "reopen everything from last time" startup preference), then quit.
func quitApp(a fyne.App, win fyne.Window, manager *viewer.Manager) {
	if names := manager.UnsavedTabNames(); len(names) > 0 {
		dialog.NewCustomConfirm("Unsaved changes", "Quit Anyway", "Cancel",
			widget.NewLabel("These tabs have unsaved changes that will be lost:\n\n• "+strings.Join(names, "\n• ")),
			func(ok bool) {
				if ok {
					quitNow(a, win, manager)
				}
			}, win).Show()
		return
	}
	quitNow(a, win, manager)
}

func quitNow(a fyne.App, win fyne.Window, manager *viewer.Manager) {
	saveMainWindowGeometry(a, win)
	manager.SaveOpenFilesForNextLaunch()
	a.Quit()
}

// ── Menu + tray (mirror each other; see CLAUDE.md "System tray + main menu") ──

func buildMenu(a fyne.App, win fyne.Window, manager *viewer.Manager) *fyne.MainMenu {
	// Explicit Cmd/Ctrl+Q so the shortcut runs quitApp (with its unsaved-
	// changes check) rather than relying on the platform's default Quit.
	quitItem := fyne.NewMenuItem("Quit", func() { fyne.Do(func() { quitApp(a, win, manager) }) })
	quitItem.Shortcut = &desktop.CustomShortcut{KeyName: fyne.KeyQ, Modifier: fyne.KeyModifierShortcutDefault}
	fileMenu := fyne.NewMenu("File",
		fyne.NewMenuItem("Open...", func() { manager.OpenDialog() }),
		fyne.NewMenuItem("Open Recent...", func() { showRecentDialog(win, manager) }),
		fyne.NewMenuItem("Close Tab", func() { manager.CloseCurrentTab() }),
		fyne.NewMenuItem("Save to PDF...", func() { saveCurrentTabToPDF(win, manager) }),
		fyne.NewMenuItem(revealLabel(), func() { revealCurrentTab(win, manager) }),
		fyne.NewMenuItem("Copy Path", func() { copyCurrentTabPath(win, manager) }),
		fyne.NewMenuItemSeparator(),
		quitItem,
	)
	viewMenu := fyne.NewMenu("View",
		fyne.NewMenuItem("Show All Windows", func() { showAllWindows(); win.RequestFocus() }),
		fyne.NewMenuItem("Hide All Windows", func() { hideAllWindows() }),
		fyne.NewMenuItemSeparator(),
		fyne.NewMenuItem("Startup Behavior...", func() { showStartupPreferenceDialog(a, win) }),
		fyne.NewMenuItemSeparator(),
		fyne.NewMenuItem("Light Theme", func() { setLightTheme(a) }),
		fyne.NewMenuItem("Dark Theme", func() { setDarkTheme(a) }),
		fyne.NewMenuItem("System Theme", func() { setSystemTheme(a) }),
	)
	helpItems := []*fyne.MenuItem{
		fyne.NewMenuItem("Help", func() { showHelp(a) }),
	}
	if samples := sampleFilesMenuItem(win, manager); samples != nil {
		helpItems = append(helpItems, samples)
	}
	helpItems = append(helpItems,
		fyne.NewMenuItem("Release Notes", func() { showReleaseNotes(a) }),
		fyne.NewMenuItem("Check for Updates", func() { checkForUpdatesManual(a) }),
		fyne.NewMenuItem("About", func() { showAbout(a) }),
	)
	helpMenu := fyne.NewMenu("Help", helpItems...)
	return fyne.NewMainMenu(fileMenu, viewMenu, helpMenu)
}

// setupSystemTray mirrors the main menu. Tray callbacks fire off the main
// goroutine, so every body is wrapped in fyne.Do (CLAUDE.md "fyne.Do is
// mandatory").
func setupSystemTray(a fyne.App, win fyne.Window, manager *viewer.Manager) {
	desk, ok := a.(desktop.App)
	if !ok {
		return // not a desktop driver
	}
	trayItems := []*fyne.MenuItem{
		fyne.NewMenuItem("Show All Windows", func() { fyne.Do(func() { showAllWindows(); win.RequestFocus() }) }),
		fyne.NewMenuItem("Hide All Windows", func() { fyne.Do(hideAllWindows) }),
		fyne.NewMenuItemSeparator(),
		fyne.NewMenuItem("Open...", func() { fyne.Do(func() { win.Show(); win.RequestFocus(); manager.OpenDialog() }) }),
		fyne.NewMenuItem("Open Recent...", func() { fyne.Do(func() { win.Show(); win.RequestFocus(); showRecentDialog(win, manager) }) }),
		fyne.NewMenuItem("Close Tab", func() { fyne.Do(func() { manager.CloseCurrentTab() }) }),
		fyne.NewMenuItem("Save to PDF...", func() { fyne.Do(func() { win.Show(); win.RequestFocus(); saveCurrentTabToPDF(win, manager) }) }),
		fyne.NewMenuItem(revealLabel(), func() { fyne.Do(func() { revealCurrentTab(win, manager) }) }),
		fyne.NewMenuItem("Copy Path", func() { fyne.Do(func() { copyCurrentTabPath(win, manager) }) }),
		fyne.NewMenuItemSeparator(),
		fyne.NewMenuItem("Startup Behavior...", func() { fyne.Do(func() { win.Show(); win.RequestFocus(); showStartupPreferenceDialog(a, win) }) }),
		fyne.NewMenuItemSeparator(),
		fyne.NewMenuItem("Light Theme", func() { fyne.Do(func() { setLightTheme(a) }) }),
		fyne.NewMenuItem("Dark Theme", func() { fyne.Do(func() { setDarkTheme(a) }) }),
		fyne.NewMenuItem("System Theme", func() { fyne.Do(func() { setSystemTheme(a) }) }),
		fyne.NewMenuItemSeparator(),
		fyne.NewMenuItem("Help", func() { fyne.Do(func() { showHelp(a) }) }),
	}
	if samples := sampleFilesMenuItem(win, manager); samples != nil {
		trayItems = append(trayItems, samples)
	}
	trayItems = append(trayItems,
		fyne.NewMenuItem("Release Notes", func() { fyne.Do(func() { showReleaseNotes(a) }) }),
		fyne.NewMenuItem("Check for Updates", func() { checkForUpdatesManual(a) }),
		fyne.NewMenuItem("About", func() { fyne.Do(func() { showAbout(a) }) }),
		fyne.NewMenuItemSeparator(),
		fyne.NewMenuItem("Quit", func() { fyne.Do(func() { quitApp(a, win, manager) }) }),
	)
	menu := fyne.NewMenu(appName, trayItems...)
	desk.SetSystemTrayMenu(menu)
	desk.SetSystemTrayIcon(resourceKrankyBearReaderPng)

	// Hover tooltip on the tray icon (Windows/macOS; no-op on Linux) --
	// desktop.App has no tooltip setter, but fyne.io/systray (what Fyne's
	// own driver already uses internally for the tray icon) does. Deferred
	// slightly since, unlike Fyne's own SetSystemTrayIcon call above, a raw
	// systray.SetTooltip call has no built-in retry/caching if the tray
	// isn't fully ready yet.
	time.AfterFunc(300*time.Millisecond, func() {
		systray.SetTooltip(appName)
	})
}

// showQuickFileMenu pops up Open, Open Recent (a submenu of the actual recent
// files) and Save to PDF — the same actions as the main/tray menus, but
// reachable from the tab row (the macOS menu bar is far from the content).
// Fyne's DocTabs can't report where its "+" button is, so the popup is
// anchored at the tab row's right edge (Fyne shifts it left to stay on
// screen). Built on each click so the recent list is always current.
func showQuickFileMenu(win fyne.Window, manager *viewer.Manager) {
	{
		menu := fyne.NewMenu("",
			fyne.NewMenuItem("Open...", func() { manager.OpenDialog() }),
			manager.RecentMenuItem(),
			fyne.NewMenuItem("Save to PDF...", func() { saveCurrentTabToPDF(win, manager) }),
			fyne.NewMenuItemSeparator(),
			fyne.NewMenuItem(revealLabel(), func() { revealCurrentTab(win, manager) }),
			fyne.NewMenuItem("Copy Path", func() { copyCurrentTabPath(win, manager) }),
		)
		canvas := win.Canvas()
		widget.ShowPopUpMenuAtPosition(menu, canvas, fyne.NewPos(canvas.Size().Width, 40))
	}
}

// saveCurrentTabToPDF is the File-menu/tray "Save to PDF..." action: it
// reaches whichever tab is currently selected without the user needing to
// open that PDF's Bookmarks/TOC panel first. Only a PDF tab has anything to
// save, so anything else gets a one-line explanation instead of doing
// nothing silently — the user just clicked Save, so they get told why
// nothing happened, unlike CloseCurrentTab's silent no-selection guard.
func saveCurrentTabToPDF(win fyne.Window, manager *viewer.Manager) {
	if !manager.CanSaveCurrentTab() {
		dialog.ShowInformation("Save to PDF", "Select a PDF tab first to save its bookmarks/TOC.", win)
		return
	}
	manager.SaveCurrentTab()
}

// ── Startup behavior preference ──────────────────────────────────────────────
// What to reopen automatically on launch: nothing (default), just the most
// recently opened file, or every file that was still open at last quit.
// Command-line/drag-launched files always take precedence (see main()).

const (
	prefStartupMode     = "reader.startupMode"
	startupModeNone     = "none"
	startupModeLastFile = "last"
	startupModeAllFiles = "all"
)

// openStartupFiles applies the startup preference. Errors (e.g. a file
// that's since been moved or deleted) are swallowed rather than shown: this
// runs on every launch, and nagging the user with a dialog every single time
// until they manually clear the stale entry would be worse than just not
// reopening it.
func openStartupFiles(a fyne.App, manager *viewer.Manager) {
	switch a.Preferences().StringWithFallback(prefStartupMode, startupModeNone) {
	case startupModeLastFile:
		if recent := manager.RecentFiles(); len(recent) > 0 {
			_ = manager.OpenFile(recent[0])
		}
	case startupModeAllFiles:
		for _, p := range manager.FilesOpenAtLastQuit() {
			_ = manager.OpenFile(p)
		}
	}
}

// showStartupPreferenceDialog lets the user choose the startup behavior
// above. Modeled on the same RadioGroup-in-a-CustomConfirm pattern used by
// the PDF Bookmarks panel's own Save dialog.
func showStartupPreferenceDialog(a fyne.App, win fyne.Window) {
	const (
		optNone = "Don't reopen anything"
		optLast = "Reopen the most recently opened file"
		optAll  = "Reopen every file that was open at last quit"
	)

	selected := optNone
	switch a.Preferences().StringWithFallback(prefStartupMode, startupModeNone) {
	case startupModeLastFile:
		selected = optLast
	case startupModeAllFiles:
		selected = optAll
	}

	choice := widget.NewRadioGroup([]string{optNone, optLast, optAll}, nil)
	choice.SetSelected(selected)
	content := container.NewVBox(widget.NewLabel("When KrankyBear Reader launches:"), choice)

	d := dialog.NewCustomConfirm("Startup Behavior", "Save", "Cancel", content, func(ok bool) {
		if !ok {
			return
		}
		switch choice.Selected {
		case optLast:
			a.Preferences().SetString(prefStartupMode, startupModeLastFile)
		case optAll:
			a.Preferences().SetString(prefStartupMode, startupModeAllFiles)
		default:
			a.Preferences().SetString(prefStartupMode, startupModeNone)
		}
	}, win)
	d.Resize(fyne.NewSize(420, 220))
	d.Show()
}

// showRecentDialog lists recently opened files (read fresh from preferences
// each time, so no native-menu rebuild is needed). Clicking one opens it;
// "Clear Recent List" empties it. Modeled on pdfviewer's showRecentDialog.
func showRecentDialog(win fyne.Window, manager *viewer.Manager) {
	recent := manager.RecentFiles()
	if len(recent) == 0 {
		dialog.ShowInformation("Recent Files", "No recent files yet.", win)
		return
	}

	var d dialog.Dialog
	list := container.NewVBox()
	for _, p := range recent {
		p := p // capture
		btn := widget.NewButton(filepath.Base(p)+"  —  "+filepath.Dir(p), func() {
			if d != nil {
				d.Hide()
			}
			if err := manager.OpenFile(p); err != nil {
				dialog.ShowError(fmt.Errorf("failed to open %s: %w", filepath.Base(p), err), win)
			}
		})
		btn.Alignment = widget.ButtonAlignLeading
		list.Add(btn)
	}

	clearBtn := widget.NewButton("Clear Recent List", func() {
		manager.ClearRecent()
		if d != nil {
			d.Hide()
		}
	})
	clearBtn.Importance = widget.DangerImportance

	content := container.NewBorder(nil, clearBtn, nil, nil, container.NewVScroll(list))
	d = dialog.NewCustom("Recent Files", "Close", content, win)
	d.Resize(fyne.NewSize(640, 420))
	d.Show()
}

// "Now this is not the end. It is not even the beginning of the end. But it is, perhaps, the end of the beginning." Winston Churchill, November 10, 1942
