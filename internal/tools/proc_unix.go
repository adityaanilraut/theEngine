//go:build unix

package tools

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// SetProcessGroup places cmd in its own process group so signals reach its children.
func SetProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// KillProcessGroup sends SIGKILL to cmd's process group, falling back to cmd.Process.Kill.
func KillProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		_ = cmd.Process.Kill()
	}
}

// shellCommand runs command through bash (or sh) in its own process group so
// cancellation stops the whole process tree (SIGTERM first, then SIGKILL).
func shellCommand(ctx context.Context, command string) *exec.Cmd {
	sh := "/bin/sh"
	if p, err := exec.LookPath("bash"); err == nil {
		sh = p
	}
	cmd := exec.CommandContext(ctx, sh, "-c", command)
	cmd.Env = append(os.Environ(), "PAGER=cat", "GIT_PAGER=cat", "GIT_TERMINAL_PROMPT=0")
	SetProcessGroup(cmd)
	cmd.Cancel = func() error {
		pgid := -cmd.Process.Pid
		if err := syscall.Kill(pgid, syscall.SIGTERM); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if err := syscall.Kill(pgid, 0); errors.Is(err, syscall.ESRCH) {
				return nil
			}
			time.Sleep(25 * time.Millisecond)
		}
		if err := syscall.Kill(pgid, syscall.SIGKILL); errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		} else {
			return err
		}
	}
	cmd.WaitDelay = 2 * time.Second
	return cmd
}
