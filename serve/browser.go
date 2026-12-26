package serve

import (
	"fmt"
	"os/exec"
	"runtime"
	"strings"
)

// browserCommand returns the command that opens url in the system browser.
func browserCommand(goos, url string) (string, []string) {
	switch goos {
	case "darwin":
		return "open", []string{url}
	case "windows":
		// rundll32 hands the URL to the default browser without a shell, so
		// characters such as & are not interpreted.
		return "rundll32", []string{"url.dll,FileProtocolHandler", url}
	default:
		return "xdg-open", []string{url}
	}
}

// OpenBrowser asks the operating system to open url in the default browser.
// It does not wait for the browser. Only http URLs are opened.
func OpenBrowser(url string) error {
	if !strings.HasPrefix(url, "http://") {
		return fmt.Errorf("not an http URL: %q", url)
	}
	name, args := browserCommand(runtime.GOOS, url)
	cmd := exec.Command(name, args...)
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait() // reap the helper; its exit status does not matter
	return nil
}
