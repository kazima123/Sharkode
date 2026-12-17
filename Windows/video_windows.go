package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

var captureHelperSHA string

func verifiedVideoHelper() string {
	exe, e := os.Executable()
	if e != nil || len(captureHelperSHA) != 64 {
		return ""
	}
	path := filepath.Join(filepath.Dir(exe), "media", "sharkode-video.exe")
	f, e := os.Open(path)
	if e != nil {
		return ""
	}
	defer f.Close()
	sum := sha256.New()
	if _, e = io.Copy(sum, f); e != nil || hex.EncodeToString(sum.Sum(nil)) != captureHelperSHA {
		return ""
	}
	return path
}
func videoHelper() string            { return localEncoder.ready(time.Now(), verifiedVideoHelper) }
func (*winDesktop) videoReady() bool { return videoHelper() != "" }
func (d *winDesktop) runVideo(parent context.Context, target string, emit func(screenContext, []byte, [][]byte) error) error {
	wakeDisplayForView()
	relay := parent.Value(relayCaptureKey{}) == true
	normal := func() error { return d.captureVideo(parent, target, emit, false, relay) }
	if !isDisplay(target) {
		return normal()
	}
	quality, _ := parent.Value(qualityKey{}).(string)
	return runDisplayVideoLoop(parent, captureDesktopAccess, secureDesktopAvailable, normal, func() error {
		return secureStreamVideo(parent, target, quality, parent.Value(pacedVideoKey{}) == true, relay, quality == "direct-fast", emit)
	})
}

func runDisplayVideoLoop(ctx context.Context, desktopAccess func() error, secureAvailable func() bool, normal, secure func() error) error {
	for ctx.Err() == nil {
		if desktopAccess() == nil {
			err := normal()
			if err == nil || ctx.Err() != nil || desktopAccess() == nil {
				return err
			}
			// Wait briefly for Windows to finish updating WTS session lock state
			// alongside the Winlogon desktop switch before probing the service.
			timer := time.NewTimer(150 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			if desktopAccess() == nil {
				continue
			}
			if !secureAvailable() {
				return errSecureDesktop
			}
			continue
		}
		err := secure()
		if !errors.Is(err, errDesktopRestored) {
			if err != nil && ctx.Err() == nil {
				return fmt.Errorf("%s %w", errSecureDesktop, err)
			}
			return err
		}
		timer := time.NewTimer(150 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	return ctx.Err()
}

func (d *winDesktop) captureVideo(parent context.Context, target string, emit func(screenContext, []byte, [][]byte) error, compat, dedup bool) error {
	helperPath := videoHelper()
	if helperPath == "" {
		return invalidVideo
	}
	var hwnd uintptr
	var selector string
	var selected monitor
	if isDisplay(target) {
		m, err := selectMonitor(monitors(), target)
		if err != nil {
			return err
		}
		selected = m
		selector = m.source()
	} else {
		_, v, ok := strings.Cut(target, "/")
		u, e := strconv.ParseUint(v, 16, 64)
		if !ok || e != nil || u == 0 {
			return invalidVideo
		}
		hwnd = uintptr(u)
		selector = fmt.Sprintf("hwnd=%d", u)
	}
	geometryNow := func() (screenContext, error) {
		if e := captureDesktopAccess(); e != nil {
			return screenContext{}, e
		}
		if hwnd != 0 {
			return windowGeometry(hwnd, target)
		}
		sc, err := displayGeometry(target)
		if err != nil {
			return sc, err
		}
		if sc.monitor != selected {
			return sc, errors.New("显示器已变化，请重新连接。")
		}
		return sc, nil
	}
	initial, e := geometryNow()
	if e != nil {
		return e
	}
	w, h := initial.width, initial.height
	if w <= 0 || h <= 0 {
		return invalidVideo
	}
	edge, rate := videoProfile(parent)
	if w > edge || h > edge {
		if w >= h {
			h = h * edge / w
			w = edge
		} else {
			w = w * edge / h
			h = edge
		}
	}
	w = w / 2 * 2
	h = h / 2 * 2
	if w < 2 || h < 2 {
		return invalidVideo
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	// Source selection is a validated native handle; never substitute the display
	// for a closed or protected window. The software MF encoder also works on PCs
	// without an accessible hardware encoder.
	fps := 60
	if parent.Value(pacedVideoKey{}) == true {
		fps = 30
		if parent.Value(qualityKey{}) == "relay-low" {
			fps = 24
		}
	}
	format := "format=nv12"
	if dedup {
		format = relayFilter(fps)
	}
	filter := fmt.Sprintf("gfxcapture=%s:display_border=1:capture_cursor=1:max_framerate=%d:width=%d:height=%d:resize_mode=scale_aspect,hwdownload,format=bgra,%s", selector, fps, w, h, format)
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error"}
	if compat {
		args = append(args, "-f", "gdigrab", "-framerate", "30", "-i", fmt.Sprintf("hwnd=%d", hwnd), "-vf", fmt.Sprintf("scale=%d:%d,%s", w, h, format))
	} else {
		args = append(args, "-filter_complex", filter)
	}
	if dedup {
		args = append(args, "-fps_mode", "vfr")
	}
	args = append(args, videoEncoderArgs(parent.Value(relayCaptureKey{}) == true, compat, parent.Value(qualityKey{}) == "direct-fast", rate)...)
	cmd := exec.CommandContext(ctx, helperPath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, e := cmd.StdoutPipe()
	if e != nil {
		return e
	}
	if e = cmd.Start(); e != nil {
		if parent.Err() == nil && captureDesktopAccess() == nil {
			localEncoder.failed(time.Now())
		}
		return e
	}
	var got atomic.Bool
	timer := time.AfterFunc(6*time.Second, func() {
		if !got.Load() {
			cancel()
		}
	})
	defer timer.Stop()
	go func() {
		ticker := time.NewTicker(160 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, e := geometryNow(); e != nil {
					cancel()
					return
				}
			}
		}
	}()
	e = decodeFLV(out, func(b []byte, sets [][]byte) error {
		sc, e := geometryNow()
		if e != nil {
			return e
		}
		if sc.width != initial.width || sc.height != initial.height {
			return errors.New("窗口发生变化，请等待下一帧。")
		}
		got.Store(true)
		return emit(sc, b, sets)
	})
	cancel()
	_ = cmd.Wait()
	if !got.Load() && parent.Err() == nil {
		if _, check := geometryNow(); check == nil {
			if dedup {
				// Older bundled helpers may lack mpdecimate. Preserve the original source.
				return d.captureVideo(parent, target, emit, compat, false)
			}
			if hwnd != 0 {
				if !compat {
					return d.captureVideo(parent, target, emit, true, parent.Value(relayCaptureKey{}) == true)
				}
			} else {
				localEncoder.failed(time.Now())
			}
		}
	}
	return e
}
