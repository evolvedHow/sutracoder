// Package clipboard is a drop-in replacement for github.com/atotto/clipboard
// (wired in via a go.mod replace directive). The upstream package probes for
// xclip/xsel/wl-copy/powershell.exe with exec.LookPath in an init function;
// on WSL, whose PATH carries dozens of slow /mnt/c entries, that added
// ~0.4 s to every sutracoder start. This version probes lazily, on first use
// (bubbles' textarea only calls it for ctrl+v paste).
package clipboard

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
)

// Primary selects the X11 primary selection instead of the clipboard
// (kept for API compatibility).
var Primary bool

// Unsupported reports whether no clipboard utility was found. It is only
// meaningful after the first ReadAll/WriteAll call.
var Unsupported bool

var (
	once      sync.Once
	pasteArgs []string
	copyArgs  []string
	trimDos   bool

	errMissing = errors.New("no clipboard utility available: install xclip, xsel, or wl-clipboard")
)

// detect picks a clipboard backend on first use.
func detect() {
	has := func(names ...string) bool {
		for _, n := range names {
			if _, err := exec.LookPath(n); err != nil {
				return false
			}
		}
		return true
	}
	switch {
	case os.Getenv("WAYLAND_DISPLAY") != "" && has("wl-copy", "wl-paste"):
		pasteArgs, copyArgs = []string{"wl-paste", "--no-newline"}, []string{"wl-copy"}
	case has("xclip"):
		pasteArgs, copyArgs = []string{"xclip", "-out", "-selection", "clipboard"}, []string{"xclip", "-in", "-selection", "clipboard"}
	case has("xsel"):
		pasteArgs, copyArgs = []string{"xsel", "--output", "--clipboard"}, []string{"xsel", "--input", "--clipboard"}
	case has("termux-clipboard-get", "termux-clipboard-set"):
		pasteArgs, copyArgs = []string{"termux-clipboard-get"}, []string{"termux-clipboard-set"}
	case has("clip.exe", "powershell.exe"):
		pasteArgs, copyArgs = []string{"powershell.exe", "-NoProfile", "Get-Clipboard"}, []string{"clip.exe"}
		trimDos = true
	default:
		Unsupported = true
	}
}

// ReadAll returns the clipboard contents.
func ReadAll() (string, error) {
	once.Do(detect)
	if Unsupported {
		return "", errMissing
	}
	out, err := exec.Command(pasteArgs[0], pasteArgs[1:]...).Output()
	if err != nil {
		return "", err
	}
	s := string(out)
	if trimDos {
		s = strings.TrimSuffix(s, "\r\n")
	}
	return s, nil
}

// WriteAll replaces the clipboard contents.
func WriteAll(text string) error {
	once.Do(detect)
	if Unsupported {
		return errMissing
	}
	cmd := exec.Command(copyArgs[0], copyArgs[1:]...)
	cmd.Stdin = strings.NewReader(text)
	return cmd.Run()
}
