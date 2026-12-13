package main

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// pickFolder shows the operating system's own folder dialog and returns the folder chosen ("" when the user cancelled). The web
// page cannot do this itself: a browser never tells a page where a folder is.
func pickFolder(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	var cmd *exec.Cmd

	switch runtime.GOOS {
	case "windows":
		// * a hidden, topmost owner window makes the dialog appear in front of the browser instead of behind it
		const script = `[Console]::OutputEncoding = [Text.Encoding]::UTF8
Add-Type -AssemblyName System.Windows.Forms
$owner = New-Object System.Windows.Forms.Form -Property @{ TopMost = $true }
$d = New-Object System.Windows.Forms.FolderBrowserDialog
$d.Description = 'Choose the folder that holds the Super Mario Maker archive (.7z) files'
if ($d.ShowDialog($owner) -eq 'OK') { [Console]::Out.Write($d.SelectedPath) }`

		cmd = exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-STA", "-WindowStyle", "Hidden", "-Command", script)
	case "darwin":
		cmd = exec.CommandContext(ctx, "osascript", "-e", `POSIX path of (choose folder with prompt "Choose the folder that holds the archive (.7z) files")`)
	default:
		cmd = exec.CommandContext(ctx, "zenity", "--file-selection", "--directory", "--title=Choose the folder that holds the archive (.7z) files")
	}

	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && runtime.GOOS != "windows" {
			return "", nil // * zenity and osascript exit with an error when the dialog is cancelled
		}

		return "", errors.New("cannot open the folder dialog (" + err.Error() + "); type the folder instead")
	}

	return strings.TrimRight(strings.TrimSpace(string(out)), `/`), nil
}
