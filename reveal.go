package main

import (
	"os/exec"
	"path/filepath"
	"runtime"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/dialog"

	"reader/internal/viewer"
)

// revealInFileManager shows path selected in Finder / Explorer (on Linux,
// opens its folder — there is no portable "select" there).
func revealInFileManager(path string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", "-R", path).Start()
	case "windows":
		return exec.Command("explorer", "/select,"+filepath.Clean(path)).Start()
	default:
		return exec.Command("xdg-open", filepath.Dir(path)).Start()
	}
}

// revealCurrentTab is the "Reveal in Finder/Explorer" action for the
// selected tab's file.
func revealCurrentTab(win fyne.Window, manager *viewer.Manager) {
	path := manager.CurrentPath()
	if path == "" {
		dialog.ShowInformation("Reveal File", "Open a file first.", win)
		return
	}
	if err := revealInFileManager(path); err != nil {
		dialog.ShowError(err, win)
	}
}

// copyCurrentTabPath copies the selected tab's full file path to the clipboard.
func copyCurrentTabPath(win fyne.Window, manager *viewer.Manager) {
	path := manager.CurrentPath()
	if path == "" {
		dialog.ShowInformation("Copy Path", "Open a file first.", win)
		return
	}
	win.Clipboard().SetContent(path)
}

// revealLabel is the OS-appropriate menu text for revealing a file.
func revealLabel() string {
	switch runtime.GOOS {
	case "darwin":
		return "Reveal in Finder"
	case "windows":
		return "Show in Explorer"
	default:
		return "Show in File Manager"
	}
}
