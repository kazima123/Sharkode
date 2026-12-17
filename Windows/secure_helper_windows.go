//go:build windows

package main

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func runSecureHelper(bootstrap string) error {
	suffix, ok := strings.CutPrefix(bootstrap, secureHelperPrefix)
	id, okSuffix := strings.CutSuffix(suffix, ".bootstrap")
	if !ok || !okSuffix || len(id) != 32 {
		return errors.New("invalid secure helper bootstrap pipe")
	}
	if _, err := hex.DecodeString(id); err != nil {
		return err
	}
	userInfo, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || !userInfo.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		return windows.ERROR_ACCESS_DENIED
	}
	var session uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session); err != nil {
		return err
	}
	if !validSecureSession(session) || windows.WTSGetActiveConsoleSessionId() != session {
		return errSecureUnavailable
	}
	state, pid, err := querySecureService()
	if err != nil || state != running {
		return errSecureUnavailable
	}
	parent, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		defer windows.CloseHandle(parent)
		_, _ = windows.WaitForSingleObject(parent, windows.INFINITE)
		cancel()
	}()
	setup, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	conn, err := dialSecurePipe(setup, bootstrap, pid)
	if err != nil {
		return err
	}
	defer conn.Close()
	if deadline, ok := setup.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	var config secureBootstrap
	if err := readSecureFrame(conn, &config); err != nil {
		return err
	}
	if config.ParentPID != pid || config.Pipe != secureHelperPrefix+id {
		return errors.New("invalid secure helper configuration")
	}
	if err := ownSecureEncoderJob(); err != nil {
		return err
	}
	setDesktopDPIAwareness()
	pipe, err := makeSecurePipe(config.Pipe, secureSystemACL, true)
	if err != nil {
		return err
	}
	if err := writeSecureFrame(conn, secureResponse{OK: true}); err != nil {
		windows.CloseHandle(pipe)
		return err
	}
	// The broker closes its end after consuming the acknowledgement.
	var ack [1]byte
	_, _ = conn.Read(ack[:])
	_ = conn.Close()
	var input secureInput
	err = serveSecurePipe(ctx, config.Pipe, secureSystemACL, pipe, func(ctx context.Context, pipe windows.Handle, conn *os.File) {
		var client uint32
		if windows.GetNamedPipeClientProcessId(pipe, &client) != nil || client != pid || windows.WTSGetActiveConsoleSessionId() != session {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		var token [32]byte
		if _, err := io.ReadFull(conn, token[:]); err != nil || subtle.ConstantTimeCompare(token[:], config.Token[:]) != 1 {
			return
		}
		securePipeRequest(ctx, conn, func(ctx context.Context, req secureRequest, emit func(secureResponse) error) error {
			return handleSecureRequest(ctx, session, req, emit, &input)
		})
	})
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// The helper keeps the job handle for its lifetime. Windows terminates any
// remaining encoder processes even if the broker has to terminate the helper.
func ownSecureEncoderJob() error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return err
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return err
	}
	if err := windows.AssignProcessToJobObject(job, windows.CurrentProcess()); err != nil {
		windows.CloseHandle(job)
		return err
	}
	return nil
}

func withInputDesktop(fn func(string) error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	previous, _, err := user.NewProc("GetThreadDesktop").Call(uintptr(windows.GetCurrentThreadId()))
	if previous == 0 {
		return fmt.Errorf("get thread desktop: %w", err)
	}
	desk, _, err := user.NewProc("OpenInputDesktop").Call(0, 0, uintptr(windows.MAXIMUM_ALLOWED))
	if desk == 0 {
		return fmt.Errorf("open input desktop: %w", err)
	}
	defer user.NewProc("CloseDesktop").Call(desk)
	var name [256]uint16
	var size uint32
	if ok, _, err := user.NewProc("GetUserObjectInformationW").Call(desk, 2, uintptr(unsafe.Pointer(&name[0])), uintptr(len(name)*2), uintptr(unsafe.Pointer(&size))); ok == 0 {
		return fmt.Errorf("name input desktop: %w", err)
	}
	set := user.NewProc("SetThreadDesktop")
	if ok, _, err := set.Call(desk); ok == 0 {
		return fmt.Errorf("attach to input desktop: %w", err)
	}
	defer func() {
		if ok, _, _ := set.Call(previous); ok == 0 {
			// Never return a desktop-bound thread to the Go scheduler.
			os.Exit(1)
		}
	}()
	return fn(windows.UTF16ToString(name[:]))
}

func wakeSecureDisplay() {
	windows.NewLazySystemDLL("kernel32.dll").NewProc("SetThreadExecutionState").Call(2) // ES_DISPLAY_REQUIRED
	_ = send([]inputRecord{mouseRecord(1, 0)})
}

func wireSecureMonitor(m monitor) secureMonitor {
	return secureMonitor{secureBounds: secureBounds{m.id, m.left, m.top, m.width, m.height}, Primary: m.primary}
}

func handleSecureRequest(ctx context.Context, session uint32, req secureRequest, emit func(secureResponse) error, input *secureInput) error {
	switch req.Method {
	case "streamVideo":
		return streamSecureDesktop(ctx, session, req, emit)
	case "control":
		if req.Bounds == nil {
			return errors.New("missing secure display bounds")
		}
		gesture, err := parseSecureGesture(req.Gesture)
		if err != nil {
			return err
		}
		sas := gesture.name == "manualKey" && secureSAS(gesture.text)
		input.mu.Lock()
		defer input.mu.Unlock()
		if err := withInputDesktop(func(name string) error {
			if err := secureDesktopAccess(session, name, req.AllowUnlockedSecure); err != nil {
				return err
			}
			sc := req.Bounds.screen()
			m, err := selectMonitor(monitors(), sc.displayID)
			if err != nil || sc.left != m.left || sc.top != m.top || sc.width != m.width || sc.height != m.height {
				return errors.New("secure display geometry changed")
			}
			if sas {
				return nil
			}
			return input.control(gesture, sc, session, req.AllowUnlockedSecure)
		}); err != nil {
			return err
		}
		if sas {
			// The SCM service can call SendSAS without a signed UIAccess manifest.
			return emit(secureResponse{Kind: "secureAttention"})
		}
		return emit(secureResponse{Kind: "control", OK: true})
	}
	var reply secureResponse
	if err := withInputDesktop(func(name string) error {
		switch req.Method {
		case "ping", "status":
			version := releaseVersion
			if version == "" {
				version = "1"
			}
			reply = secureResponse{Kind: "status", Status: &secureStatus{true, session, name, !strings.EqualFold(name, "Default"), version}}
		case "monitors":
			reply = secureResponse{Kind: "monitors", Monitors: []secureMonitor{}}
			for _, m := range monitors() {
				reply.Monitors = append(reply.Monitors, wireSecureMonitor(m))
			}
		case "captureStill":
			if err := secureDesktopAccess(session, name, req.AllowUnlockedSecure); err != nil {
				return err
			}
			wakeSecureDisplay()
			m, err := selectMonitor(monitors(), req.Target)
			if err != nil {
				return err
			}
			screen := wireSecureMonitor(m)
			scale := math.Min(1, 1800/float64(max(m.width, m.height)))
			w, h := max(1, int(float64(m.width)*scale)), max(1, int(float64(m.height)*scale))
			reply = secureResponse{Kind: "still", Monitor: &screen, Width: m.width, Height: m.height, Left: m.left, Top: m.top, DesktopName: name}
			return captureBGRA(screen.screen(), w, h, func(bgra []byte) error {
				reply.JPEG, err = encodeDesktopJPEG(bgra, w, h)
				return err
			})
		default:
			return errors.New("unsupported secure desktop request")
		}
		return nil
	}); err != nil {
		return err
	}
	return emit(reply)
}

func secureVideoArgs(w, h, fps int, relay, fast bool, rate string) []string {
	args := []string{"-hide_banner", "-loglevel", "error", "-f", "rawvideo", "-pix_fmt", "bgra",
		"-s", fmt.Sprintf("%dx%d", w, h), "-r", fmt.Sprint(fps), "-i", "pipe:0", "-vf", "format=nv12"}
	return append(args, videoEncoderArgs(relay, true, fast, rate)...)
}

func streamSecureDesktop(parent context.Context, session uint32, req secureRequest, emit func(secureResponse) error) error {
	var m monitor
	if err := withInputDesktop(func(name string) error {
		if err := secureDesktopAccess(session, name, req.AllowUnlockedSecure); err != nil {
			return err
		}
		wakeSecureDisplay()
		var err error
		m, err = selectMonitor(monitors(), req.Target)
		return err
	}); err != nil {
		return err
	}
	exe, err := secureExecutable()
	if err != nil {
		return err
	}
	expected := filepath.Join(filepath.Dir(exe), "media", "sharkode-video.exe")
	resolved, err := filepath.EvalSymlinks(expected)
	if err != nil || !strings.EqualFold(expected, resolved) {
		return invalidVideo
	}
	if err := protectedSecurePath(resolved); err != nil {
		return err
	}
	path := verifiedVideoHelper()
	if path == "" {
		return invalidVideo
	}
	edge, rate := videoProfile(context.WithValue(parent, qualityKey{}, req.Quality))
	w, h := m.width, m.height
	if w > edge || h > edge {
		if w >= h {
			w, h = edge, h*edge/w
		} else {
			w, h = w*edge/h, edge
		}
	}
	w, h = w/2*2, h/2*2
	if w < 2 || h < 2 {
		return invalidVideo
	}
	fps := 24
	if req.Paced || req.Quality == "relay-low" {
		fps = 20
	}
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	cmd := exec.CommandContext(ctx, path, secureVideoArgs(w, h, fps, req.Relay, req.Fast, rate)...)
	cmd.Dir = filepath.Dir(path)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer out.Close()
	if err := cmd.Start(); err != nil {
		return err
	}
	frame := wireSecureMonitor(m)
	var desktopName atomic.Value
	desktopName.Store("")
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		defer in.Close()
		ticker := time.NewTicker(time.Second / time.Duration(fps))
		defer ticker.Stop()
		bgra := make([]byte, w*h*4)
		for ctx.Err() == nil {
			err := withInputDesktop(func(name string) error {
				if err := secureDesktopAccess(session, name, req.AllowUnlockedSecure); err != nil {
					return err
				}
				current, err := selectMonitor(monitors(), req.Target)
				if err != nil || current != m {
					return errors.New("secure display geometry changed")
				}
				desktopName.Store(name)
				return captureBGRA(frame.screen(), w, h, func(pixels []byte) error {
					copy(bgra, pixels)
					return nil
				})
			})
			if err == nil {
				_, err = in.Write(bgra)
			}
			if err != nil {
				cancel(err)
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	decodeErr := decodeFLV(out, func(payload []byte, sets [][]byte) error {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		return emit(secureResponse{Kind: "frame", Monitor: &frame, Width: m.width, Height: m.height,
			Left: m.left, Top: m.top, Payload: payload, Sets: sets, DesktopName: desktopName.Load().(string)})
	})
	cancel(decodeErr)
	<-writerDone
	waitErr := cmd.Wait()
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, io.EOF) {
		return cause
	}
	if waitErr != nil {
		return waitErr
	}
	return invalidVideo
}
