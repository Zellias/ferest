package main

import (
	"os"
	"os/exec"
	"syscall"
)

const hasShellMenu = true

// setShellMenu adds or removes "send with Ferest" in Explorer's right-click menu
// for the current user.
func setShellMenu(on bool) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	for _, kind := range []string{`*`, `Directory`} {
		key := `HKCU\Software\Classes\` + kind + `\shell\Ferest`
		commands := [][]string{{"delete", key, "/f"}}
		if on {
			commands = [][]string{
				{"add", key, "/ve", "/d", "ارسال با فرست", "/f"},
				{"add", key, "/v", "Icon", "/d", exe, "/f"},
				{"add", key + `\command`, "/ve", "/d", `"` + exe + `" "%1"`, "/f"},
			}
		}
		for _, args := range commands {
			cmd := exec.Command("reg", args...)
			cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
			if err := cmd.Run(); err != nil && on {
				return err
			}
		}
	}
	return nil
}
