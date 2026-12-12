//go:build windows || systray

package app

import (
	"context"
	"runtime"
	"sync"
	"time"

	"github.com/78tacos/dnscrypt-updater/internal/autostart"
	"github.com/78tacos/dnscrypt-updater/internal/proxyconf"
	"github.com/getlantern/systray"
)

func trayIcon() []byte {
	if len(iconICO) > 0 {
		return iconICO
	}
	return iconPNG
}

// RunTray blocks in the system-tray event loop until Quit.
func RunTray(rt *Runtime) error {
	ctx, cancel := context.WithCancel(context.Background())
	rt.cancel = cancel
	systray.Run(func() { rt.onReady(ctx) }, func() { cancel() })
	return nil
}

func (rt *Runtime) onReady(ctx context.Context) {
	systray.SetIcon(trayIcon())
	systray.SetTooltip(AppName)
	systray.SetTitle(AppName)

	mTitle := systray.AddMenuItem(AppName+" "+AppVersion, "Downloads official dnscrypt-proxy and can install it for this system")
	mTitle.Disable()
	mLocal := systray.AddMenuItem("Local: checking…", "")
	mLocal.Disable()
	mRemote := systray.AddMenuItem("GitHub: checking…", "")
	mRemote.Disable()
	mAsset := systray.AddMenuItem("Official asset: checking…", "Minisign-signed GitHub archive")
	mAsset.Disable()
	systray.AddSeparator()
	mCheck := systray.AddMenuItem("Check now", "Poll official DNSCrypt/dnscrypt-proxy releases")
	mOpen := systray.AddMenuItem("Open GitHub release page", "Open the official upstream release")
	systray.AddSeparator()
	mSettings := systray.AddMenuItem("Configure dnscrypt-proxy…", "Open the local settings UI")
	mAuto := systray.AddMenuItemCheckbox(autostart.Label(runtime.GOOS), autostart.Help(runtime.GOOS), false)
	mPending := systray.AddMenuItem("Apply pending settings", "Copy queued settings into the install dir and restart the service (may prompt for Administrator)")
	mPending.Hide()
	systray.AddSeparator()
	mMore := systray.AddMenuItem("More", "Install, skip, and snooze")
	mInstall := mMore.AddSubMenuItem("Install dnscrypt-proxy", "Download, minisign-verify, and install for this system")
	mSkip := mMore.AddSubMenuItem("Skip this version", "Do not notify again for the current GitHub tag")
	mSnooze := mMore.AddSubMenuItem("Snooze 24 hours", "Suppress notifications for a day")
	mQuit := systray.AddMenuItem("Quit", "Quit "+AppName)

	autoWarned := false
	var autostartMu sync.Mutex
	syncAutostart := func() {
		autostartMu.Lock()
		defer autostartMu.Unlock()
		on, err := runtimeAutostart{}.Enabled()
		if err != nil {
			mAuto.Uncheck()
			mAuto.Disable()
			if !autoWarned {
				autoWarned = true
				rt.Log.Warn("start with OS", "err", err)
			}
			return
		}
		autoWarned = false
		mAuto.Enable()
		mAuto.SetTitle(autostart.Label(runtime.GOOS))
		if on {
			mAuto.Check()
		} else {
			mAuto.Uncheck()
		}
	}

	var busyMu sync.Mutex
	installing, applying := false, false
	setBusy := func(flag *bool, v bool) {
		busyMu.Lock()
		*flag = v
		busyMu.Unlock()
	}

	applyStatus := func() {
		busyMu.Lock()
		defer busyMu.Unlock()
		res := rt.snapshot()
		syncAutostart()
		systray.SetTooltip(tooltipFor(res))
		mLocal.SetTitle(statusMenuTitle(res))
		mRemote.SetTitle(remoteMenuTitle(res))
		mAsset.SetTitle(assetMenuTitle(res))
		if installing {
			mInstall.SetTitle("Installing dnscrypt-proxy…")
		} else {
			mInstall.SetTitle(installMenuTitle(res))
		}
		if res.ReleaseURL == "" {
			mOpen.Disable()
		} else {
			mOpen.Enable()
		}
		if res.OfficialAssetURL == "" || installing {
			mInstall.Disable()
		} else {
			mInstall.Enable()
		}
		if proxyconf.ReadPending(rt.Paths.Pending).Present {
			mPending.Show()
			if applying {
				mPending.Disable()
			} else {
				mPending.Enable()
			}
		} else {
			mPending.Disable()
			mPending.Hide()
		}
	}

	syncAutostart()

	go func() {
		run := func(force bool) {
			res, err := rt.poll(ctx, force)
			if err != nil {
				applyStatus()
				return
			}
			if res.ShouldNotify {
				rt.maybeNotify(res)
			}
			applyStatus()
		}
		run(false)
		for {
			d := rt.interval()
			timer := time.NewTimer(d)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				run(false)
			}
		}
	}()

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-mCheck.ClickedCh:
				res, _ := rt.poll(ctx, true)
				if res.ShouldNotify {
					rt.maybeNotify(res)
				}
				applyStatus()
			case <-mInstall.ClickedCh:
				setBusy(&installing, true)
				mInstall.Disable()
				mInstall.SetTitle("Installing dnscrypt-proxy…")
				// Install relaunches this exe with ShellExecute "runas" when the
				// process is not already elevated, then waits for that process.
				res, err := rt.Install(ctx)
				if err != nil {
					rt.Log.Warn("install", "err", err)
				} else {
					rt.Log.Info("install", "msg", res.Message, "path", res.BinaryPath)
				}
				setBusy(&installing, false)
				applyStatus()
			case <-mOpen.ClickedCh:
				if err := rt.openRelease(); err != nil {
					rt.Log.Warn("open release", "err", err)
				}
			case <-mSkip.ClickedCh:
				if err := rt.skipCurrentRemote(); err != nil {
					rt.Log.Warn("skip", "err", err)
				} else {
					rt.Log.Info("skipped version", "tag", rt.snapshot().RemoteVersion)
				}
			case <-mSnooze.ClickedCh:
				if err := rt.snooze(); err != nil {
					rt.Log.Warn("snooze", "err", err)
				} else {
					rt.Log.Info("snoozed 24h")
				}
			case <-mSettings.ClickedCh:
				if _, err := rt.OpenSettings(ctx); err != nil {
					rt.Log.Warn("settings ui", "err", err)
				}
			case <-mAuto.ClickedCh:
				cur, err := runtimeAutostart{}.Enabled()
				if err != nil {
					rt.Log.Warn("start with OS", "err", err)
					syncAutostart()
					break
				}
				if err := (runtimeAutostart{}).Set(!cur); err != nil {
					rt.Log.Warn("start with OS", "err", err)
				}
				syncAutostart()
			case <-mPending.ClickedCh:
				setBusy(&applying, true)
				mPending.Disable()
				mPending.SetTitle("Applying pending settings…")
				res, err := rt.ApplyPending(ctx)
				if err != nil {
					rt.Log.Warn("apply pending", "err", err)
				} else {
					rt.Log.Info("apply pending", "msg", res.Message)
				}
				mPending.SetTitle("Apply pending settings")
				setBusy(&applying, false)
				applyStatus()
			case <-mQuit.ClickedCh:
				systray.Quit()
				return
			case <-rt.menuPing:
				applyStatus()
			}
		}
	}()
}
