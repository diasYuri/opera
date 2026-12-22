package platform

import (
	"context"
	"os/exec"
	"runtime"
)

func RunShell(ctx context.Context, workspace, command string) (string, error) {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd.exe", "/C", command)
	} else {
		cmd = exec.CommandContext(ctx, "bash", "-c", command)
	}
	cmd.Dir = workspace
	output, err := cmd.CombinedOutput()
	return string(output), err
}
