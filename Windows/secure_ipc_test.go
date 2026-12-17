package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"reflect"
	"testing"
	"time"
)

func TestSecureFraming(t *testing.T) {
	monitor := secureMonitor{secureBounds: secureBounds{"$display-1", -1920, 0, 1920, 1080}, Primary: true}
	message := secureResponse{Kind: "frame", Monitor: &monitor, Left: -1920, Width: 1920, Height: 1080,
		DesktopName: "Winlogon", Sets: [][]byte{{1, 2}, {3}}, Payload: []byte{4, 5}}
	var pipe bytes.Buffer
	if err := writeSecureFrame(&pipe, message); err != nil {
		t.Fatal(err)
	}
	var result secureResponse
	if err := readSecureFrame(&pipe, &result); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(message, result) {
		t.Fatalf("frame lost its payload or display geometry: %#v", result)
	}
	if err := readSecureFrame(&pipe, &result); !errors.Is(err, io.EOF) {
		t.Fatalf("read after complete frame: %v", err)
	}
	for _, n := range []uint32{0, maxSecureFrame + 1} {
		var prefix [4]byte
		binary.BigEndian.PutUint32(prefix[:], n)
		if err := readSecureFrame(bytes.NewReader(prefix[:]), &result); !errors.Is(err, errSecureFrameSize) {
			t.Fatalf("invalid length %d did not fail before reading payload: %v", n, err)
		}
	}
	if err := writeSecureFrame(&pipe, make([]byte, maxSecureFrame)); !errors.Is(err, errSecureFrameSize) || pipe.Len() != 0 {
		t.Fatalf("oversized writer left data in the pipe: %v", err)
	}
	if err := readSecureFrame(bytes.NewReader([]byte{0, 0, 0, 2, '{'}), &result); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated payload: %v", err)
	}
}

func TestSecureClientControlWhileStreaming(t *testing.T) {
	for _, restore := range []bool{true, false} {
		t.Run(map[bool]string{true: "desktopRestored", false: "cancelled"}[restore], func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			control := make(chan struct{})
			streamClosed := make(chan struct{})
			frame := make(chan struct{})
			client := secureClient{dial: func(context.Context) (io.ReadWriteCloser, error) {
				c, s := net.Pipe()
				go func() {
					defer s.Close()
					_ = s.SetDeadline(time.Now().Add(3 * time.Second))
					var req secureRequest
					if readSecureFrame(s, &req) != nil {
						return
					}
					switch req.Method {
					case "streamVideo":
						defer close(streamClosed)
						if writeSecureFrame(s, secureResponse{Kind: "frame", Payload: []byte{1}}) != nil {
							return
						}
						select {
						case <-control:
						case <-ctx.Done():
						}
						if restore {
							_ = writeSecureFrame(s, secureResponse{Kind: "desktopRestored"})
						}
						_, _ = s.Read(make([]byte, 1))
					case "control":
						close(control)
						_ = writeSecureFrame(s, secureResponse{Kind: "control", OK: true})
					}
				}()
				return c, nil
			}}
			errs := make(chan error, 1)
			go func() {
				errs <- client.call(ctx, secureRequest{Method: "streamVideo"}, func(secureResponse) error {
					close(frame)
					return nil
				})
			}()
			select {
			case <-frame:
			case <-ctx.Done():
				t.Fatal("stream did not emit its first frame")
			}
			if err := client.call(ctx, secureRequest{Method: "control"}, func(reply secureResponse) error {
				if !reply.OK {
					return errors.New("control was not acknowledged")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			want := errDesktopRestored
			if !restore {
				cancel()
				want = context.Canceled
			}
			if err := <-errs; !errors.Is(err, want) {
				t.Fatalf("stream termination = %v, want %v", err, want)
			}
			select {
			case <-streamClosed:
			case <-time.After(time.Second):
				t.Fatal("server did not observe the stream closure")
			}
		})
	}
}

func TestSecureServiceCLIRouting(t *testing.T) {
	for _, flag := range []string{"--service", "--install-service", "--uninstall-service", "--start-service"} {
		if handled, err := secureServiceCLI([]string{flag, "extra"}); !handled || err == nil {
			t.Fatalf("%s fell through or accepted unused arguments", flag)
		}
	}
	if handled, err := secureServiceCLI([]string{"--secure-helper"}); !handled || err == nil {
		t.Fatal("helper entry must require bootstrap configuration")
	}
	if handled, err := secureServiceCLI([]string{"--updated"}); handled || err != nil {
		t.Fatal("service modes intercepted an existing host flag")
	}
}
