package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

const maxSecureFrame = 8 << 20

var (
	errSecureFrameSize   = errors.New("invalid secure desktop frame size")
	errDesktopRestored   = errors.New("default desktop restored")
	errSecureUnavailable = errors.New("secure desktop service unavailable")
	errSecureDesktop     = errors.New("电脑已锁屏或处于安全桌面。请在电脑端设置中安装并启用锁屏服务，或先解锁电脑。")
)

type secureServiceState string

const (
	notInstalled secureServiceState = "notInstalled"
	stopped      secureServiceState = "stopped"
	running      secureServiceState = "running"
	outdated     secureServiceState = "outdated"
)

type secureStatus struct {
	Running        bool   `json:"running"`
	SessionID      uint32 `json:"sessionId"`
	DesktopName    string `json:"desktopName"`
	SecureDesktop  bool   `json:"secureDesktop"`
	ServiceVersion string `json:"serviceVersion"`
}

type secureBounds struct {
	DisplayID string `json:"displayID"`
	Left      int    `json:"left"`
	Top       int    `json:"top"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
}

type secureMonitor struct {
	secureBounds
	Primary bool `json:"primary"`
}

type secureRequest struct {
	AllowUnlockedSecure bool                       `json:"allowUnlockedSecure,omitempty"`
	Method              string                     `json:"method"`
	Target              string                     `json:"target,omitempty"`
	Quality             string                     `json:"quality,omitempty"`
	Paced               bool                       `json:"paced,omitempty"`
	Relay               bool                       `json:"relay,omitempty"`
	Fast                bool                       `json:"fast,omitempty"`
	Gesture             map[string]json.RawMessage `json:"gesture,omitempty"`
	Bounds              *secureBounds              `json:"ctx,omitempty"`
}

type secureError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *secureError) Error() string { return e.Message }

type secureResponse struct {
	Kind        string          `json:"kind"`
	Status      *secureStatus   `json:"status,omitempty"`
	Monitors    []secureMonitor `json:"monitors,omitempty"`
	Monitor     *secureMonitor  `json:"monitor,omitempty"`
	Width       int             `json:"width,omitempty"`
	Height      int             `json:"height,omitempty"`
	Left        int             `json:"left"`
	Top         int             `json:"top"`
	JPEG        []byte          `json:"jpeg,omitempty"`
	Sets        [][]byte        `json:"sets,omitempty"`
	Payload     []byte          `json:"payload,omitempty"`
	DesktopName string          `json:"desktopName,omitempty"`
	OK          bool            `json:"ok,omitempty"`
	Error       *secureError    `json:"error,omitempty"`
}

func writeSecureFrame(w io.Writer, msg any) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if len(data) == 0 || len(data) > maxSecureFrame {
		return errSecureFrameSize
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(data)))
	if n, err := w.Write(header[:]); err != nil {
		return err
	} else if n != len(header) {
		return io.ErrShortWrite
	}
	n, err := w.Write(data)
	if err == nil && n != len(data) {
		return io.ErrShortWrite
	}
	return err
}

func readSecureFrame(r io.Reader, msg any) error {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(header[:])
	if n == 0 || n > maxSecureFrame {
		return errSecureFrameSize
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(r, data); err != nil {
		return err
	}
	return json.Unmarshal(data, msg)
}

type secureClient struct {
	dial func(context.Context) (io.ReadWriteCloser, error)
}

var localSecureClient = secureClient{dial: openSecureServicePipe}

func (c secureClient) call(ctx context.Context, req secureRequest, receive func(secureResponse) error) error {
	conn, err := c.dial(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if err := writeSecureFrame(conn, req); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	for {
		var reply secureResponse
		if err := readSecureFrame(conn, &reply); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		switch reply.Kind {
		case "desktopRestored":
			return errDesktopRestored
		case "error":
			if reply.Error != nil {
				return reply.Error
			}
			return errSecureUnavailable
		}
		if err := receive(reply); err != nil || reply.Kind != "frame" {
			return err
		}
	}
}

func (c secureClient) request(req secureRequest) (secureResponse, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var result secureResponse
	err := c.call(ctx, req, func(reply secureResponse) error {
		result = reply
		return nil
	})
	return result, err
}

func secureDesktopAvailable() bool {
	reply, err := localSecureClient.request(secureRequest{Method: "status"})
	return err == nil && reply.Status != nil && reply.Status.Running && reply.Status.SecureDesktop
}

func (b secureBounds) screen() screenContext {
	return screenContext{displayID: b.DisplayID, left: b.Left, top: b.Top, width: b.Width, height: b.Height, at: time.Now()}
}

func (r secureResponse) screen(target string) screenContext {
	sc := r.Monitor.secureBounds.screen()
	sc.secure = true
	sc.monitor = monitor{id: r.Monitor.DisplayID, primary: r.Monitor.Primary, left: sc.left, top: sc.top, width: sc.width, height: sc.height}
	sc.displayID, sc.title = target, r.DesktopName
	return sc
}

func secureCaptureDisplay(target string) ([]byte, screenContext, string, error) {
	reply, err := localSecureClient.request(secureRequest{Method: "captureStill", Target: target})
	if err != nil {
		return nil, screenContext{}, "", err
	}
	if reply.Kind != "still" || reply.Monitor == nil {
		return nil, screenContext{}, "", errSecureUnavailable
	}
	return reply.JPEG, reply.screen(target), reply.DesktopName, nil
}

func secureStreamVideo(ctx context.Context, target, quality string, paced, relay, fast bool, emit func(screenContext, []byte, [][]byte) error) error {
	req := secureRequest{Method: "streamVideo", Target: target, Quality: quality, Paced: paced, Relay: relay, Fast: fast}
	return localSecureClient.call(ctx, req, func(reply secureResponse) error {
		if reply.Kind != "frame" || reply.Monitor == nil {
			return invalidVideo
		}
		return emit(reply.screen(target), reply.Payload, reply.Sets)
	})
}

func secureControl(gesture map[string]json.RawMessage, sc screenContext) error {
	bounds := secureBounds{sc.displayID, sc.left, sc.top, sc.width, sc.height}
	reply, err := localSecureClient.request(secureRequest{Method: "control", Gesture: gesture, Bounds: &bounds})
	if err == nil && !reply.OK {
		return errSecureUnavailable
	}
	return err
}

func secureServiceCLI(args []string) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	switch args[0] {
	case "--secure-helper":
		if len(args) != 2 {
			return true, fmt.Errorf("--secure-helper requires a bootstrap pipe")
		}
		return true, runSecureHelper(args[1])
	case "--service", "--install-service", "--uninstall-service", "--start-service":
		if len(args) != 1 {
			return true, fmt.Errorf("unexpected arguments to %s", args[0])
		}
		switch args[0] {
		case "--service":
			return true, runSecureService()
		case "--install-service":
			return true, installSecureService()
		case "--uninstall-service":
			return true, uninstallSecureService()
		default:
			return true, startSecureService()
		}
	}
	return false, nil
}
