package apply

import (
	"context"
	"fmt"
	"strings"
	"time"
)

const (
	defaultSCPollInterval = 200 * time.Millisecond
	defaultSCStopTimeout  = 30 * time.Second
)

type scRunFunc func(ctx context.Context, dir, name string, args ...string) ([]byte, error)

// parseSCQuery parses `sc query dnscrypt-proxy` output and returns the Windows
// service state token (e.g. "RUNNING", "STOP_PENDING", "STOPPED") and whether
// the service exists.
func parseSCQuery(out []byte) (state string, installed bool) {
	state, installed, _ = parseSCQueryDetailed(out)
	return state, installed
}

func parseSCQueryDetailed(out []byte) (state string, installed, notFound bool) {
	text := strings.ToUpper(string(out))
	if strings.Contains(text, "1060") || strings.Contains(text, "DOES NOT EXIST") {
		return "", false, true
	}
	installed = strings.Contains(text, "SERVICE_NAME") || strings.Contains(text, "STATE")
	if !installed {
		return "", false, false
	}
	for _, line := range strings.Split(text, "\n") {
		trim := strings.TrimSpace(line)
		if !strings.HasPrefix(trim, "STATE") {
			continue
		}
		if idx := strings.Index(trim, ":"); idx >= 0 {
			if st := matchSCStateToken(trim[idx+1:]); st != "" {
				return st, true, false
			}
		}
	}
	return matchSCStateToken(text), true, false
}

func matchSCStateToken(s string) string {
	// Check *_PENDING tokens before STOPPED/RUNNING/PAUSED.
	for _, tok := range []string{
		"STOP_PENDING",
		"START_PENDING",
		"PAUSE_PENDING",
		"CONTINUE_PENDING",
		"STOPPED",
		"RUNNING",
		"PAUSED",
	} {
		if strings.Contains(s, tok) {
			return tok
		}
	}
	return ""
}

func queryWindowsService(ctx context.Context, run scRunFunc) (ServiceStatus, string, error) {
	out, err := run(ctx, "", "sc", "query", "dnscrypt-proxy")
	if ctx.Err() != nil {
		return ServiceStatus{}, "", ctx.Err()
	}
	state, installed, notFound := parseSCQueryDetailed(out)
	if notFound {
		return ServiceStatus{}, "", nil
	}
	if !installed {
		if err != nil {
			msg := strings.TrimSpace(string(out))
			if msg == "" {
				msg = err.Error()
			}
			return ServiceStatus{}, "", fmt.Errorf("sc query dnscrypt-proxy: %s", msg)
		}
		return ServiceStatus{}, "", nil
	}
	return ServiceStatus{
		Installed: true,
		Running:   state == "RUNNING",
	}, state, nil
}

func waitForServiceStopped(ctx context.Context, run scRunFunc, pollInterval, timeout time.Duration) error {
	if pollInterval <= 0 {
		pollInterval = defaultSCPollInterval
	}
	if timeout <= 0 {
		timeout = defaultSCStopTimeout
	}
	deadline := time.Now().Add(timeout)
	lastState := "UNKNOWN"
	for {
		st, state, err := queryWindowsService(ctx, run)
		if err != nil {
			return err
		}
		if !st.Installed || state == "STOPPED" {
			return nil
		}
		if state != "" {
			lastState = state
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("timed out waiting for service to stop (last state: %s)", lastState)
		}
		wait := pollInterval
		if rem := time.Until(deadline); rem < wait {
			wait = rem
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func stopWindowsService(ctx context.Context, run scRunFunc, pollInterval, timeout time.Duration) error {
	out, err := run(ctx, "", "sc", "stop", "dnscrypt-proxy")
	if err != nil {
		text := strings.ToUpper(string(out))
		if strings.Contains(text, "1062") || strings.Contains(text, "NOT BEEN STARTED") ||
			strings.Contains(text, "1060") || strings.Contains(text, "DOES NOT EXIST") {
			return nil
		}
		// Error 1061 (cannot accept control messages) can occur when the service
		// is already STOP_PENDING; verify via sc query before failing.
		if strings.Contains(text, "1061") || strings.Contains(text, "CANNOT ACCEPT CONTROL MESSAGES") {
			st, state, qerr := queryWindowsService(ctx, run)
			if qerr != nil {
				return fmt.Errorf("sc stop dnscrypt-proxy: %w", qerr)
			}
			if !st.Installed || state == "STOPPED" {
				return nil
			}
			if state == "STOP_PENDING" {
				if werr := waitForServiceStopped(ctx, run, pollInterval, timeout); werr != nil {
					return fmt.Errorf("sc stop dnscrypt-proxy: %w", werr)
				}
				return nil
			}
		}
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("sc stop dnscrypt-proxy: %s", msg)
	}
	if err := waitForServiceStopped(ctx, run, pollInterval, timeout); err != nil {
		return fmt.Errorf("sc stop dnscrypt-proxy: %w", err)
	}
	return nil
}

func startWindowsService(ctx context.Context, run scRunFunc, pollInterval, timeout time.Duration) error {
	if pollInterval <= 0 {
		pollInterval = defaultSCPollInterval
	}
	if timeout <= 0 {
		timeout = defaultSCStopTimeout
	}
	deadline := time.Now().Add(timeout)

	// If a previous instance is still shutting down, wait for STOPPED before
	// calling sc start so we never mistake error 1056 on a dying instance for
	// a running service.
	if _, state, _ := queryWindowsService(ctx, run); state == "STOP_PENDING" {
		if err := waitForServiceStopped(ctx, run, pollInterval, time.Until(deadline)); err != nil {
			return fmt.Errorf("sc start dnscrypt-proxy: %w", err)
		}
	}

	const maxRetries = 5
	for attempt := 0; attempt < maxRetries; attempt++ {
		out, err := run(ctx, "", "sc", "start", "dnscrypt-proxy")
		if err == nil {
			return nil
		}
		text := strings.ToUpper(string(out))
		isAlreadyStarted := strings.Contains(text, "1056") || strings.Contains(text, "ALREADY BEEN STARTED")
		isBusy := strings.Contains(text, "1061") || strings.Contains(text, "CANNOT ACCEPT CONTROL MESSAGES")
		if isAlreadyStarted || isBusy {
			_, state, _ := queryWindowsService(ctx, run)
			switch state {
			case "RUNNING", "START_PENDING":
				if isAlreadyStarted {
					return nil
				}
			case "STOP_PENDING":
				rem := time.Until(deadline)
				if rem <= 0 {
					return fmt.Errorf("sc start dnscrypt-proxy: timed out waiting for previous instance to stop")
				}
				if werr := waitForServiceStopped(ctx, run, pollInterval, rem); werr != nil {
					return fmt.Errorf("sc start dnscrypt-proxy: %w", werr)
				}
				continue
			case "STOPPED":
				// Old instance finished stopping right as sc start ran; retry start.
				if time.Now().Before(deadline) {
					continue
				}
			}
		}
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("sc start dnscrypt-proxy: %s", msg)
	}
	return fmt.Errorf("sc start dnscrypt-proxy: exceeded retry attempts while service was stopping")
}
