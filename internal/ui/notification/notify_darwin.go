//go:build darwin

package notification

import (
	"os"
	"os/exec"

	"github.com/gen2brain/beeep"
)

// terminalBundleIDs maps $TERM_PROGRAM to a macOS bundle identifier so a
// clicked notification can activate (focus) the terminal window that ran
// SkyNet.
var terminalBundleIDs = map[string]string{
	"Apple_Terminal": "com.apple.Terminal",
	"iTerm.app":      "com.googlecode.iterm2",
	"WarpTerminal":   "dev.warp.Warp-Stable",
	"vscode":         "com.microsoft.VSCode",
	"WezTerm":        "com.github.wez.wezterm",
	"ghostty":        "com.mitchellh.ghostty",
	"Hyper":          "co.zeit.hyper",
	"Tabby":          "org.tabby",
	"alacritty":      "org.alacritty",
	"kitty":          "net.kovidgoyal.kitty",
}

// terminalBundleID returns the bundle identifier for the current terminal,
// or an empty string when it cannot be determined.
func terminalBundleID() string {
	return terminalBundleIDs[os.Getenv("TERM_PROGRAM")]
}

// platformNotify sends a desktop notification. On macOS it prefers
// terminal-notifier so a click on the notification activates the terminal
// window. The terminal's bundle identifier is passed as -sender so the
// notification is attributed to an app macOS already allows; without it
// modern macOS silently drops notifications from unidentified CLI senders.
// When the terminal cannot be identified, or terminal-notifier is missing
// or fails, it falls back to beeep (osascript).
func platformNotify(title, message string, icon any) error {
	if id := terminalBundleID(); id != "" {
		if tn, err := exec.LookPath("terminal-notifier"); err == nil {
			args := []string{
				"-title", title,
				"-message", message,
				"-group", "SkyNet",
				"-sender", id,
				"-activate", id,
			}
			if err := exec.Command(tn, args...).Run(); err == nil {
				return nil
			}
		}
	}
	return beeep.Notify(title, message, icon)
}
