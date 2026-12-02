// Package notify delivers desktop notifications and decides when a task is worth one.
package notify

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// Notifier shows one notification on the user's desktop. url is opened when the user clicks it.
type Notifier interface {
	Notify(ctx context.Context, title, body, url string) error
}

// WindowsToast shows Windows toast notifications through PowerShell, with no extra installation.
// Toasts need an application identity; Windows PowerShell's own is used, so they appear under that name.
type WindowsToast struct {
	bin string
}

// NewWindowsToast returns a notifier for this machine, or an error where toasts are not available.
func NewWindowsToast() (*WindowsToast, error) {
	if runtime.GOOS != "windows" {
		return nil, errors.New("desktop notifications are only implemented for Windows")
	}
	bin, err := exec.LookPath("powershell.exe")
	if err != nil {
		return nil, fmt.Errorf("powershell.exe not found: %w", err)
	}
	return &WindowsToast{bin: bin}, nil
}

// The texts reach the script through environment variables and are XML-escaped there,
// so nothing in a task title can become script or markup.
const toastScript = `
$ErrorActionPreference = 'Stop'
[Windows.UI.Notifications.ToastNotificationManager, Windows.UI.Notifications, ContentType = WindowsRuntime] | Out-Null
[Windows.Data.Xml.Dom.XmlDocument, Windows.Data.Xml.Dom.XmlDocument, ContentType = WindowsRuntime] | Out-Null
$esc = { param($s) [System.Security.SecurityElement]::Escape($s) }
$xml = New-Object Windows.Data.Xml.Dom.XmlDocument
$xml.LoadXml('<toast activationType="protocol" launch="' + (& $esc $env:KANBO_TOAST_URL) + '"><visual><binding template="ToastGeneric"><text>' +
  (& $esc $env:KANBO_TOAST_TITLE) + '</text><text>' + (& $esc $env:KANBO_TOAST_BODY) + '</text></binding></visual></toast>')
$toast = New-Object Windows.UI.Notifications.ToastNotification $xml
$appId = '{1AC14E77-02E7-4E5D-B744-2EB1AE5198B7}\WindowsPowerShell\v1.0\powershell.exe'
[Windows.UI.Notifications.ToastNotificationManager]::CreateToastNotifier($appId).Show($toast)
`

func (w *WindowsToast) Notify(ctx context.Context, title, body, url string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, w.bin, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", "-")
	cmd.Stdin = strings.NewReader(toastScript)
	cmd.Env = append(os.Environ(), "KANBO_TOAST_TITLE="+title, "KANBO_TOAST_BODY="+body, "KANBO_TOAST_URL="+url)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if i := strings.IndexByte(msg, '\n'); i >= 0 {
			msg = msg[:i]
		}
		return fmt.Errorf("toast: %w: %s", err, msg)
	}
	return nil
}
