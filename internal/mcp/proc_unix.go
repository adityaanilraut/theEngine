//go:build unix

package mcp

import (
	"os/exec"

	"github.com/adityaanilraut/theEngine/internal/tools"
)

func setProcessGroup(cmd *exec.Cmd)  { tools.SetProcessGroup(cmd) }
func killProcessGroup(cmd *exec.Cmd) { tools.KillProcessGroup(cmd) }
