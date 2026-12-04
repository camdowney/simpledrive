package syncclient

import (
	"context"
	"errors"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const desktopName = "simpledrive-sync.desktop"

func openURL(target string) error {
	cmd := exec.Command("xdg-open", target)
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

// pickFolder shows the desktop's own folder chooser; ok=false when the user cancels it.
func pickFolder(ctx context.Context, start string) (string, bool, error) {
	args := []string{"--file-selection", "--directory", "--title=Choose a folder to sync"}
	if start != "" {
		args = append(args, "--filename="+start+"/")
	}
	out, err := exec.CommandContext(ctx, "zenity", args...).Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return strings.TrimSpace(string(out)), true, nil
}

func dataHome() string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share")
}

func autostartPath() string {
	dir, _ := os.UserConfigDir()
	return filepath.Join(dir, "autostart", desktopName)
}

func menuPath() string { return filepath.Join(dataHome(), "applications", desktopName) }

func autostartEnabled() bool {
	_, err := os.Stat(autostartPath())
	return err == nil
}

// execArg quotes for a .desktop Exec line: the spec's quoting rules, then its string escaping.
func execArg(s string) string {
	q := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "`", "\\`", `$`, `\$`).Replace(s)
	return strings.NewReplacer(`\`, `\\`, `%`, `%%`).Replace(`"` + q + `"`)
}

func desktopEntry(extra string) (string, error) {
	exe, err := entryExe()
	if err != nil {
		return "", err
	}
	return "[Desktop Entry]\nType=Application\nName=SimpleDrive Sync\n" +
		"Comment=Keep a folder in sync with your SimpleDrive\n" +
		"Exec=" + execArg(exe) + " sync" + extra + "\n" +
		"Icon=emblem-synchronizing\nTerminal=false\nCategories=Network;FileTransfer;\n", nil
}

// installMenuEntry puts the app in the desktop's menu, so it can be reopened without a terminal.
func installMenuEntry() error {
	entry, err := desktopEntry("")
	if err != nil {
		return err
	}
	return writeAtomic(menuPath(), []byte(entry), 0o644)
}

// entryExe is the installed copy when there is one, so a download run once can be thrown away.
func entryExe() (string, error) {
	if p, err := installedPath(); err == nil {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	return exe, nil
}

// refreshEntries keeps the menu and login entries on a copy that still exists.
func refreshEntries() {
	exe, err := entryExe()
	if err != nil {
		return
	}
	// A copy deleted out from under the running process mustn't be what the next login looks for.
	if _, err := os.Stat(exe); err != nil {
		return
	}
	if err := installMenuEntry(); err != nil {
		log.Printf("updating the apps menu entry: %v", err)
	}
	if autostartEnabled() {
		if err := setAutostart(true); err != nil {
			log.Printf("updating the login entry: %v", err)
		}
	}
}

func setAutostart(on bool) error {
	if !on {
		if err := os.Remove(autostartPath()); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	entry, err := desktopEntry(" -no-browser")
	if err != nil {
		return err
	}
	return writeAtomic(autostartPath(), []byte(entry), 0o644)
}
