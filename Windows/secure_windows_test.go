//go:build windows

package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestSecureClientIdentity(t *testing.T) {
	exe := "C:\\Program Files\\Sharkode\\Sharkode.exe"
	for _, tc := range []struct {
		image           string
		session, active uint32
		allowed         bool
	}{
		{"c:\\program files\\sharkode\\.\\SHARKODE.EXE", 1, 1, true},
		{"C:\\Other\\Sharkode.exe", 1, 1, false},
		{exe, 2, 1, false},
		{exe, 0, 0, false},
		{exe, ^uint32(0), ^uint32(0), false},
	} {
		if got := sameSecureClient(tc.image, exe, "", tc.session, tc.active); got != tc.allowed {
			t.Fatalf("client image %q, session %d, active %d: authorized = %v", tc.image, tc.session, tc.active, got)
		}
	}
	args, err := windows.DecomposeCommandLine(secureServiceCommand(exe))
	if err != nil || !slices.Equal(args, []string{exe, "--service"}) {
		t.Fatalf("SCM cannot recover the executable path and service mode: %v, %v", args, err)
	}
}

func TestSecurePortableImageHash(t *testing.T) {
	staged, err := stagedSecureExecutable()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(staged, `\Sharkode\Service\Sharkode.exe`) {
		t.Fatalf("service would stage outside its dedicated Program Files directory: %s", staged)
	}
	dir := t.TempDir()
	portable := filepath.Join(dir, "Sharkode.exe")
	if err := os.WriteFile(portable, []byte("portable application"), 0600); err != nil {
		t.Fatal(err)
	}
	sum, err := secureFileSHA256(portable)
	if err != nil {
		t.Fatal(err)
	}
	if !sameSecureClient(portable, staged, strings.ToUpper(sum), 1, 1) || sameSecureClient(portable, staged, sum, 2, 1) {
		t.Fatal("an admin-registered portable image must still be in the active session")
	}
	if err := os.WriteFile(portable, []byte("replaced application"), 0600); err != nil {
		t.Fatal(err)
	}
	if sameSecureClient(portable, staged, sum, 1, 1) {
		t.Fatal("a replaced portable image must require service update")
	}
	target := filepath.Join(dir, "service.exe")
	if err := os.WriteFile(target, []byte("previous service"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := copySecureBinary(portable, target, sum); err == nil {
		t.Fatal("staging accepted a changed source")
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "previous service" {
		t.Fatalf("failed staging changed the existing binary: %q, %v", data, err)
	}
}

func TestWTSSessionInfoExLive(t *testing.T) {
	var info wtsInfoEx
	if unsafe.Sizeof(info) != 232 || unsafe.Sizeof(info.Data) != 224 || unsafe.Offsetof(info.Data) != 8 ||
		unsafe.Offsetof(info.Data.SessionFlags) != 8 || unsafe.Offsetof(info.Data.Times) != 160 {
		t.Fatal("WTSSessionInfoEx layout does not match the Windows ABI")
	}
	session := windows.WTSGetActiveConsoleSessionId()
	locked, err := querySessionLock(session)
	if err != nil {
		t.Fatalf("WTSSessionInfoEx for active console session %d: %v", session, err)
	}
	if locked || sessionLocked(session) {
		t.Fatal("the interactive test session should be unlocked")
	}
	t.Logf("active console session %d is unlocked, WTSINFOEXW is %d bytes", session, unsafe.Sizeof(info))
}

func TestSecureControlGestures(t *testing.T) {
	for _, tc := range []struct {
		name, raw, parsed, text string
		enter, sas              bool
	}{
		{"manualKey", "{\"_0\":\"⌃|⌥|Del\"}", "manualKey", "⌃|⌥|Del", false, true},
		{"manualKey", "{\"_0\":\"⇧|a\"}", "manualKey", "⇧|a", false, false},
		{"manualText", "{\"_0\":\"测试\"}", "manualText", "测试", false, false},
		{"type", "{\"_0\":\"1234\",\"_1\":true}", "type", "1234", true, false},
		{"autoType", "{\"_0\":\"1234\"}", "autoType", "1234", false, false},
		{"padRelative", "{\"_0\":\"move\",\"_1\":0.25,\"_2\":-0.5}", "relative:move", "", false, false},
	} {
		g, err := parseSecureGesture(map[string]json.RawMessage{tc.name: json.RawMessage(tc.raw)})
		if err != nil || g.name != tc.parsed || g.text != tc.text || g.enter != tc.enter || secureSAS(g.text) != tc.sas {
			t.Fatalf("%s misinterpreted: %#v, %v", tc.name, g, err)
		}
		if tc.name == "padRelative" {
			sc := screenContext{left: -1001, top: -1001, width: 1001, height: 1001}
			_, _, x, y := secureRelativePoint(sc, -501, -751, g.dx, g.dy)
			px, py := relativePoint(sc, x, y)
			if px != -251 || py != -1001 {
				t.Fatalf("relative move on negative-origin display landed at %d,%d", px, py)
			}
		}
	}
	if records := unicodeInputRecords("𐐷", true); len(records) != 6 || records[0].Body[4] != 4 || records[1].Body[4] != 6 || records[4].Body[0] != 13 {
		t.Fatalf("Unicode surrogate pair or final Enter was lost: %#v", records)
	}
	records, err := manualKeyRecords("⇧|a")
	if err != nil || len(records) != 4 || records[0].Body[0] != 16 || records[1].Body[0] != 65 || records[3].Body[4] != 2 {
		t.Fatalf("manual key does not release its modifiers: %#v, %v", records, err)
	}
	for _, bad := range []string{"{\"_0\":\"move\",\"_1\":0}", "{\"_0\":\"dragUp\",\"_1\":0,\"_2\":4096}", "{\"_0\":\"unknown\",\"_1\":0,\"_2\":0}"} {
		if _, err := parseSecureGesture(map[string]json.RawMessage{"padRelative": json.RawMessage(bad)}); err == nil {
			t.Fatalf("malformed gesture was accepted: %s", bad)
		}
	}
	const virtualLeft, virtualWidth = -1920, 3840
	for _, x := range []int{-1920, -1190, -1, 0, 100, 1919} {
		absolute := secureAbsoluteAxis(x, virtualLeft, virtualWidth)
		if got := int(absolute)*virtualWidth/65536 + virtualLeft; got != x {
			t.Fatalf("virtual desktop round trip %d: got %d", x, got)
		}
	}
}

func TestSecureVideoUsesBGRAStdin(t *testing.T) {
	args := secureVideoArgs(1280, 720, 20, true, false, "1050k")
	input := []string{"-hide_banner", "-loglevel", "error", "-f", "rawvideo", "-pix_fmt", "bgra",
		"-s", "1280x720", "-r", "20", "-i", "pipe:0", "-vf", "format=nv12"}
	if !slices.Equal(args[:len(input)], input) || slices.Contains(args, "-nostdin") {
		t.Fatalf("encoder cannot read paced top-down GDI pixels: %v", args)
	}
	if !slices.Equal(args[len(input):], videoEncoderArgs(true, true, false, "1050k")) {
		t.Fatalf("secure desktop must use the existing AVC/FLV contract: %v", args)
	}
}

func TestSecureRawVideoEncoding(t *testing.T) {
	if os.Getenv("SHARKODE_MF_PROBE") != "1" {
		t.Skip("explicit packaged encoder acceptance run only")
	}
	path := verifiedVideoHelper()
	if path == "" {
		t.Fatal("missing or unverified packaged helper")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	const w, h, fps = 160, 90, 20
	cmd := exec.CommandContext(ctx, path, secureVideoArgs(w, h, fps, false, false, "550k")...)
	cmd.Stdin = bytes.NewReader(make([]byte, w*h*4*fps))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	data, err := cmd.Output()
	if err != nil {
		t.Fatalf("packaged encoder rejected raw BGRA input: %v, %.300s", err, stderr.String())
	}
	var frames int
	err = decodeFLV(bytes.NewReader(data), func(payload []byte, sets [][]byte) error {
		if frames == 0 && len(sets) < 2 {
			return errors.New("first frame cannot initialize an AVC decoder")
		}
		frames++
		return nil
	})
	if !errors.Is(err, io.EOF) || frames != fps {
		t.Fatalf("expected %d frames from raw stdin, received %d: %v", fps, frames, err)
	}
}

func TestSecureNamedPipeConcurrentRPCAndStop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	name := secureHelperPrefix + "test-" + hex.EncodeToString(randBytes(12))
	const acl = "D:P(A;;GA;;;AU)"
	pipe, err := makeSecurePipe(name, acl, true)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	frame := make(chan struct{})
	streamStopped := make(chan struct{})
	go func() {
		done <- serveSecurePipe(ctx, name, acl, pipe, func(ctx context.Context, _ windows.Handle, conn *os.File) {
			securePipeRequest(ctx, conn, func(ctx context.Context, req secureRequest, emit func(secureResponse) error) error {
				if req.Method == "control" {
					return emit(secureResponse{Kind: "control", OK: true})
				}
				defer close(streamStopped)
				if err := emit(secureResponse{Kind: "frame", Payload: []byte{1}}); err != nil {
					return err
				}
				<-ctx.Done()
				return ctx.Err()
			})
		})
	}()
	client := secureClient{dial: func(ctx context.Context) (io.ReadWriteCloser, error) {
		return dialSecurePipe(ctx, name, windows.GetCurrentProcessId())
	}}
	if unrelated, err := dialSecurePipe(ctx, name, windows.GetCurrentProcessId()+1); err == nil {
		unrelated.Close()
		t.Fatal("accepted a pipe from the wrong server process")
	}
	stream, stopStream := context.WithCancel(ctx)
	defer stopStream()
	streamErr := make(chan error, 1)
	go func() {
		streamErr <- client.call(stream, secureRequest{Method: "streamVideo"}, func(secureResponse) error {
			close(frame)
			return nil
		})
	}()
	select {
	case <-ctx.Done():
		t.Fatal("named pipe did not deliver the first video frame")
	case <-frame:
	}
	if err := client.call(ctx, secureRequest{Method: "control"}, func(reply secureResponse) error {
		if !reply.OK {
			return errors.New("control was not acknowledged")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stopStream()
	if err := <-streamErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("named pipe cancellation: %v", err)
	}
	select {
	case <-streamStopped:
	case <-ctx.Done():
		t.Fatal("server kept streaming after its client cancelled")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("named pipe accept did not shut down: %v", err)
	}
}
