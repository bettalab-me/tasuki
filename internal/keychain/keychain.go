// Package keychain unlocks the login keychain of the user running tasuki.
//
// On macOS 15 and later, Virtualization.framework needs the login keychain
// of the user starting a VM to be unlocked. A LaunchDaemon has no login
// session that would unlock it, so tasuki does it itself.
package keychain

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// Unlock unlocks the keychain at path with the password stored in
// passwordFile. The password is passed to `security` on stdin, never as an
// argument, so it does not show up in the process list.
//
// `security` reads the password from the controlling terminal when there is
// one and ignores stdin, so it would wait for typing when tasuki is run from
// a shell. It is therefore started in a new session, without a terminal.
func Unlock(ctx context.Context, path, passwordFile string) error {
	f, err := os.Open(passwordFile)
	if err != nil {
		return err
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s must be readable only by its owner (chmod 600)", passwordFile)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/security", "unlock-keychain", path)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdin = f
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		// `security` prints a prompt before reading; keep only real errors.
		msg := strings.TrimSpace(strings.ReplaceAll(out.String(), "password to unlock "+path+":", ""))
		return fmt.Errorf("unlock %s: %w: %s", path, err, msg)
	}
	return nil
}
