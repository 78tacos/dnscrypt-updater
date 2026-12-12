//go:build windows

package apply

import (
	"context"
	"os/exec"
)

func (s nativeService) Query(ctx context.Context) (ServiceStatus, error) {
	st, _, err := queryWindowsService(ctx, s.run)
	return st, err
}

func (s nativeService) Install(ctx context.Context, binPath string) error {
	return s.proxyService(ctx, binPath, "install")
}

func (s nativeService) Stop(ctx context.Context, binPath string) error {
	// Prefer sc.exe so we do not flash a dnscrypt-proxy console window.
	_ = binPath
	return stopWindowsService(ctx, s.run, defaultSCPollInterval, defaultSCStopTimeout)
}

func (s nativeService) Start(ctx context.Context, binPath string) error {
	_ = binPath
	return startWindowsService(ctx, s.run, defaultSCPollInterval, defaultSCStopTimeout)
}

func defaultService(goos string) ServiceManager {
	return nativeService{GOOS: goos, Command: func(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, name, args...)
		if dir != "" {
			cmd.Dir = dir
		}
		hideConsole(cmd)
		return cmd.CombinedOutput()
	}}
}
