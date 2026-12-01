package viewer

import (
	"encoding/json"
	"fmt"
	"path/filepath"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/storage"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
)

const (
	prefRecentFiles = "reader.recentFiles"
	maxRecentFiles  = 15

	// prefOpenAtQuit stores exactly which files were open (in tab order) when
	// the app last quit — distinct from prefRecentFiles' capped MRU history,
	// which doesn't reflect what's still open now, only what was opened at
	// some point. Read by a "reopen all files from last time" startup
	// preference (see main.go); written by SaveOpenFilesForNextLaunch, called
	// from quitApp before the window/tabs are torn down.
	prefOpenAtQuit = "reader.openFilesAtQuit"

	// prefLastPage stores a JSON-encoded map[string]int of file path -> the
	// last page viewed there, so reopening a file (Recent Files, drag-drop,
	// command line, or Startup Behavior's own auto-reopen — all funnel
	// through OpenFile) lands back where the user left off instead of
	// always at page 1. A single JSON blob rather than one preference key
	// per file: Fyne's Preferences has no native map type, and one key per
	// path would leak forever as files came and went, with no natural place
	// to prune them.
	prefLastPage = "reader.lastPage"
)

// Manager owns the tabbed document area: opening files (from the menu, tray,
// drag-drop, command line, or the Recent Files list all funnel through
// OpenFile, mirroring the single-entry-point pattern in pdfviewer's
// PDFViewer.LoadPDF), the recent-files list, and window-level shortcuts.
type Manager struct {
	app fyne.App
	win fyne.Window

	tabs        *container.DocTabs
	placeholder fyne.CanvasObject
	root        *fyne.Container

	openPaths map[string]*container.TabItem
	itemPaths map[*container.TabItem]string
	records   map[*container.TabItem]*tabRecord
	lastDir   fyne.ListableURI
}

// tabRecord holds a tab's optional hooks (see tabHooks in tab.go), keyed by
// the tab's own *container.TabItem so both close-on-tab-close and
// typedKey-on-selected-tab dispatch can find them.
type tabRecord struct {
	close      func()
	typedKey   func(*fyne.KeyEvent)
	saveDialog func()
	dirty      func() bool
}

// NewManager creates a Manager. Call Build to get the content for
// win.SetContent.
func NewManager(win fyne.Window, a fyne.App) *Manager {
	return &Manager{
		app:       a,
		win:       win,
		openPaths: map[string]*container.TabItem{},
		itemPaths: map[*container.TabItem]string{},
		records:   map[*container.TabItem]*tabRecord{},
	}
}

// Build constructs the tab area and placeholder-when-empty state, and wires
// window-level keyboard shortcuts. Call once.
func (m *Manager) Build() fyne.CanvasObject {
	m.tabs = container.NewDocTabs()
	m.tabs.CloseIntercept = func(item *container.TabItem) { m.requestCloseTab(item) }

	var recentBtn *widget.Button
	recentBtn = widget.NewButtonWithIcon("Open Recent", theme.HistoryIcon(), func() {
		menu := fyne.NewMenu("", m.RecentMenuItem())
		if item := menu.Items[0]; item.ChildMenu != nil {
			menu = item.ChildMenu
		}
		widget.ShowPopUpMenuAtRelativePosition(menu, m.win.Canvas(), fyne.NewPos(0, recentBtn.Size().Height), recentBtn)
	})
	m.placeholder = container.NewCenter(container.NewVBox(
		widget.NewLabel("Open a file to get started\n(File → Open..., or drag a file onto this window)"),
		container.NewCenter(container.NewHBox(
			widget.NewButtonWithIcon("Open File...", theme.FolderOpenIcon(), m.OpenDialog),
			recentBtn,
		)),
	))
	m.root = container.NewStack(m.placeholder)

	m.setupShortcuts()
	return m.root
}

// SetCreateTabHandler makes the tab row show its "+" button (next to the "…"
// all-tabs dropdown) and calls fn when it's clicked. No tab is created —
// fn decides what to do (main.go pops up a quick File menu).
func (m *Manager) SetCreateTabHandler(fn func()) {
	m.tabs.CreateTab = func() *container.TabItem {
		fn()
		return nil
	}
	m.tabs.Refresh()
}

func (m *Manager) forgetTab(item *container.TabItem) {
	if rec, ok := m.records[item]; ok {
		if rec.close != nil {
			rec.close()
		}
		delete(m.records, item)
	}
	delete(m.itemPaths, item)
	for p, it := range m.openPaths {
		if it == item {
			delete(m.openPaths, p)
			return
		}
	}
}

// retargetTab updates this Manager's own path-keyed bookkeeping after a PDF
// tab's view has switched itself from oldPath to newPath (see
// pdf.view.retargetTo) — a genuine "Save as a new file..." from the
// Highlights panel, never an overwrite (which never changes what path a
// tab is open on). Mirrors what OpenFile sets up for a brand-new tab, just
// against the existing item instead of creating one, so this tab now
// behaves exactly as if newPath had been opened fresh: reflected in the
// tab's own title, the open-files dedup map, and recent files.
//
// If newPath happens to already be open in a DIFFERENT tab (a rare edge
// case: saving as a file that's independently already open elsewhere),
// this still updates item's own openPaths entry, silently overwriting
// whichever tab's entry was there — leaving the dedup map briefly
// disagreeing about which tab "owns" newPath is an acceptable, unlikely-
// to-matter cost against the complexity of reconciling two tabs open on
// the same file here.
func (m *Manager) retargetTab(item *container.TabItem, oldPath, newPath string) {
	delete(m.openPaths, oldPath)
	m.openPaths[newPath] = item
	m.itemPaths[item] = newPath
	item.Text = filepath.Base(newPath)
	m.tabs.Refresh()
	m.addRecent(newPath)
}

func (m *Manager) refreshRoot() {
	if len(m.tabs.Items) == 0 {
		m.root.Objects = []fyne.CanvasObject{m.placeholder}
	} else {
		m.root.Objects = []fyne.CanvasObject{m.tabs}
	}
	m.root.Refresh()
}

// OpenFile is the single entry point for opening a document: the menu, tray,
// Recent Files list, drag-drop, and command-line arguments all call this. If
// path is already open, its existing tab is focused instead of duplicated.
func (m *Manager) OpenFile(path string) error {
	path = filepath.Clean(path)

	if item, ok := m.openPaths[path]; ok {
		m.tabs.Select(item)
		return nil
	}

	format, err := openAndDetect(path)
	if err != nil {
		return err
	}

	item := &container.TabItem{Text: filepath.Base(path)}
	initialPage := m.lastPageFor(path)
	// Looks up itemPaths[item] at call time rather than closing over path
	// directly, so this keeps recording against the right file even after
	// retargetTab below repoints itemPaths[item] at a saved-as file.
	onPageChanged := func(page int) {
		if p, ok := m.itemPaths[item]; ok {
			m.setLastPage(p, page)
		}
	}
	onRetargeted := func(oldPath, newPath string) { m.retargetTab(item, oldPath, newPath) }
	item.Content = newTabContent(m.win, path, format, initialPage, onPageChanged, onRetargeted, func(hooks tabHooks) {
		m.records[item] = &tabRecord{close: hooks.close, typedKey: hooks.typedKey, saveDialog: hooks.saveDialog, dirty: hooks.dirty}
	})
	m.openPaths[path] = item
	m.itemPaths[item] = path

	m.tabs.Append(item)
	m.tabs.Select(item)
	m.addRecent(path)
	m.refreshRoot()
	return nil
}

// OpenDialog prompts for a file to open via OpenFile. No extension filter is
// applied — this is a general-purpose reader, and an unrecognized format
// still gets a hex-view fallback rather than being refused.
func (m *Manager) OpenDialog() {
	fd := dialog.NewFileOpen(func(r fyne.URIReadCloser, err error) {
		if err != nil {
			dialog.ShowError(err, m.win)
			return
		}
		if r == nil {
			return // user cancelled
		}
		defer r.Close()

		path := r.URI().Path()
		if parent, perr := storage.Parent(r.URI()); perr == nil {
			if lister, lerr := storage.ListerForURI(parent); lerr == nil {
				m.lastDir = lister
			}
		}
		if err := m.OpenFile(path); err != nil {
			dialog.ShowError(fmt.Errorf("failed to open %s: %w", filepath.Base(path), err), m.win)
		}
	}, m.win)
	if m.lastDir != nil {
		fd.SetLocation(m.lastDir)
	}
	fd.Show()
}

// CloseCurrentTab closes the selected tab, if any (asking first if it has
// unsaved edits).
func (m *Manager) CloseCurrentTab() {
	if item := m.tabs.Selected(); item != nil {
		m.requestCloseTab(item)
	}
}

func (m *Manager) tabDirty(item *container.TabItem) bool {
	rec, ok := m.records[item]
	return ok && rec.dirty != nil && rec.dirty()
}

// requestCloseTab closes item, but first asks for confirmation when it holds
// unsaved highlight/shape/bookmark edits that closing would discard.
func (m *Manager) requestCloseTab(item *container.TabItem) {
	if !m.tabDirty(item) {
		m.closeTab(item)
		return
	}
	dialog.NewCustomConfirm("Unsaved changes", "Close Anyway", "Cancel",
		widget.NewLabel(fmt.Sprintf("%s has unsaved changes (highlights, shapes or bookmarks).\nClosing it will discard them.", item.Text)),
		func(ok bool) {
			if ok {
				m.closeTab(item)
			}
		}, m.win).Show()
}

func (m *Manager) closeTab(item *container.TabItem) {
	m.tabs.Remove(item)
	m.forgetTab(item)
	m.refreshRoot()
}

// UnsavedTabNames lists the titles of open tabs with unsaved edits, for a
// quit-time warning.
func (m *Manager) UnsavedTabNames() []string {
	var names []string
	for _, item := range m.tabs.Items {
		if m.tabDirty(item) {
			names = append(names, item.Text)
		}
	}
	return names
}

// CurrentPath returns the selected tab's file path, or "" if none.
func (m *Manager) CurrentPath() string {
	if item := m.tabs.Selected(); item != nil {
		return m.itemPaths[item]
	}
	return ""
}

// RecentMenuItem returns an "Open Recent" menu item whose submenu lists the
// actual recent files (plus Clear Recent List); disabled when there are none.
// Call it each time a menu is shown so the list is current.
func (m *Manager) RecentMenuItem() *fyne.MenuItem {
	item := fyne.NewMenuItem("Open Recent", nil)
	var entries []*fyne.MenuItem
	for _, p := range m.RecentFiles() {
		p := p
		entries = append(entries, fyne.NewMenuItem(filepath.Base(p), func() {
			if err := m.OpenFile(p); err != nil {
				dialog.ShowError(fmt.Errorf("failed to open %s: %w", filepath.Base(p), err), m.win)
			}
		}))
	}
	if len(entries) == 0 {
		item.Disabled = true
		return item
	}
	entries = append(entries, fyne.NewMenuItemSeparator(),
		fyne.NewMenuItem("Clear Recent List", func() { m.ClearRecent() }))
	item.ChildMenu = fyne.NewMenu("", entries...)
	return item
}

// CanSaveCurrentTab reports whether the selected tab supports "Save to
// PDF..." (only a PDF tab does) — for a File-menu item to check before
// bothering to call SaveCurrentTab, e.g. to show a more specific message
// than SaveCurrentTab's own generic fallback.
func (m *Manager) CanSaveCurrentTab() bool {
	item := m.tabs.Selected()
	if item == nil {
		return false
	}
	rec, ok := m.records[item]
	return ok && rec.saveDialog != nil
}

// SaveCurrentTab opens the selected tab's "Save to PDF" dialog, if it has
// one. Silently does nothing otherwise — callers that want to tell the user
// why should check CanSaveCurrentTab first.
func (m *Manager) SaveCurrentTab() {
	item := m.tabs.Selected()
	if item == nil {
		return
	}
	if rec, ok := m.records[item]; ok && rec.saveDialog != nil {
		rec.saveDialog()
	}
}

// RecentFiles returns recently opened paths, most-recent-first.
func (m *Manager) RecentFiles() []string {
	return m.app.Preferences().StringList(prefRecentFiles)
}

// ClearRecent empties the recent-files list.
func (m *Manager) ClearRecent() {
	m.app.Preferences().SetStringList(prefRecentFiles, []string{})
}

func (m *Manager) addRecent(path string) {
	existing := m.RecentFiles()
	updated := make([]string, 0, len(existing)+1)
	updated = append(updated, path)
	for _, p := range existing {
		if p != path {
			updated = append(updated, p)
		}
	}
	if len(updated) > maxRecentFiles {
		updated = updated[:maxRecentFiles]
	}
	m.app.Preferences().SetStringList(prefRecentFiles, updated)
}

// lastPageFor returns the last-viewed page recorded for path, or 1 if
// there's no record (a first-ever open, a file predating this feature, or
// a corrupt/foreign preference value — never worth failing the open over).
func (m *Manager) lastPageFor(path string) int {
	pages := m.readLastPages()
	if p, ok := pages[path]; ok && p > 0 {
		return p
	}
	return 1
}

// setLastPage records path's current page, overwriting whatever was there.
// Called on every page change (see pdf.NewView's onPageChanged) — cheap
// enough (a small JSON blob) that there's no need to throttle it.
func (m *Manager) setLastPage(path string, page int) {
	pages := m.readLastPages()
	pages[path] = page
	b, err := json.Marshal(pages)
	if err != nil {
		return
	}
	m.app.Preferences().SetString(prefLastPage, string(b))
}

func (m *Manager) readLastPages() map[string]int {
	pages := map[string]int{}
	raw := m.app.Preferences().String(prefLastPage)
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &pages) // corrupt/foreign value -> treat as empty
	}
	return pages
}

// OpenPaths returns the paths of every currently open tab, in left-to-right
// tab order — the exact working set, unlike RecentFiles' capped MRU history
// (which includes files no longer open, and drops anything past
// maxRecentFiles).
func (m *Manager) OpenPaths() []string {
	paths := make([]string, 0, len(m.tabs.Items))
	for _, item := range m.tabs.Items {
		if p, ok := m.itemPaths[item]; ok {
			paths = append(paths, p)
		}
	}
	return paths
}

// SaveOpenFilesForNextLaunch persists OpenPaths so a "reopen everything from
// last time" startup preference (see main.go) can restore this exact set.
// Called from quitApp, before the window/tabs are torn down.
func (m *Manager) SaveOpenFilesForNextLaunch() {
	m.app.Preferences().SetStringList(prefOpenAtQuit, m.OpenPaths())
}

// FilesOpenAtLastQuit returns whatever SaveOpenFilesForNextLaunch last saved
// (empty on a first-ever launch, or if nothing was open at last quit).
func (m *Manager) FilesOpenAtLastQuit() []string {
	return m.app.Preferences().StringList(prefOpenAtQuit)
}

// setupShortcuts registers Ctrl/Cmd+O (open) and Ctrl/Cmd+W (close tab) on the
// window's canvas, mirroring pdfviewer's setupShortcuts. It also installs a
// single canvas-level typed-key dispatcher: unlike the fixed Ctrl+O/Ctrl+W
// shortcuts, a PDF tab's own page-navigation keys (Space/PageDown/arrows)
// must only apply while a PDF tab is the one currently selected — a JSON or
// CSV tab shouldn't page-turn on Space. Since fyne.Canvas has only one
// SetOnTypedKey slot (a second call would silently replace the first, which
// would break with more than one PDF tab open), this dispatches to whichever
// tab is currently selected rather than each tab installing its own.
func (m *Manager) setupShortcuts() {
	c := m.win.Canvas()
	c.AddShortcut(&desktop.CustomShortcut{KeyName: fyne.KeyO, Modifier: fyne.KeyModifierShortcutDefault},
		func(fyne.Shortcut) { m.OpenDialog() })
	c.AddShortcut(&desktop.CustomShortcut{KeyName: fyne.KeyW, Modifier: fyne.KeyModifierShortcutDefault},
		func(fyne.Shortcut) { m.CloseCurrentTab() })
	c.AddShortcut(&desktop.CustomShortcut{KeyName: fyne.KeyS, Modifier: fyne.KeyModifierShortcutDefault},
		func(fyne.Shortcut) {
			if m.CanSaveCurrentTab() {
				m.SaveCurrentTab()
			} else {
				dialog.ShowInformation("Save to PDF", "Select a PDF tab first to save its changes.", m.win)
			}
		})

	c.SetOnTypedKey(func(ev *fyne.KeyEvent) {
		item := m.tabs.Selected()
		if item == nil {
			return
		}
		if rec, ok := m.records[item]; ok && rec.typedKey != nil {
			rec.typedKey(ev)
		}
	})
}
