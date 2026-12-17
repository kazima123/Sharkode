//go:build windows

package main

import (
	"context"
	"errors"
	"io"
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	secureServicePipe  = "\\\\.\\pipe\\Sharkode.SecureDesktop.v1"
	secureHelperPrefix = "\\\\.\\pipe\\Sharkode.SecureHelper."
	secureSystemACL    = "D:P(A;;GA;;;SY)"
	// FILE_GENERIC_WRITE would also grant FILE_CREATE_PIPE_INSTANCE.
	secureServiceACL = "D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;0x00120083;;;AU)"
	securePipeAccess = windows.SYNCHRONIZE | windows.FILE_READ_DATA | windows.FILE_WRITE_DATA | windows.FILE_READ_ATTRIBUTES
)

func makeSecurePipe(name, acl string, first bool) (windows.Handle, error) {
	sd, err := windows.SecurityDescriptorFromString(acl)
	if err != nil {
		return windows.InvalidHandle, err
	}
	flags := uint32(windows.PIPE_ACCESS_DUPLEX | windows.FILE_FLAG_OVERLAPPED)
	if first {
		flags |= windows.FILE_FLAG_FIRST_PIPE_INSTANCE
	}
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	return windows.CreateNamedPipe(windows.StringToUTF16Ptr(name), flags, windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS, windows.PIPE_UNLIMITED_INSTANCES, 65536, 65536, 0, &sa)
}

func acceptSecurePipe(ctx context.Context, pipe windows.Handle) error {
	ready, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(ready)
	stop, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(stop)
	stopped := make(chan struct{})
	cancelWait := context.AfterFunc(ctx, func() {
		_ = windows.SetEvent(stop)
		close(stopped)
	})
	defer func() {
		if !cancelWait() {
			<-stopped
		}
	}()
	op := windows.Overlapped{HEvent: ready}
	err = windows.ConnectNamedPipe(pipe, &op)
	switch err {
	case nil, windows.ERROR_PIPE_CONNECTED:
		return nil
	case windows.ERROR_IO_PENDING:
		var done uint32
		event, err := windows.WaitForMultipleObjects([]windows.Handle{ready, stop}, false, windows.INFINITE)
		if err == nil && event == windows.WAIT_OBJECT_0 {
			return windows.GetOverlappedResult(pipe, &op, &done, false)
		}
		_ = windows.CancelIoEx(pipe, &op)
		_ = windows.GetOverlappedResult(pipe, &op, &done, true)
		if err != nil {
			return err
		}
		return ctx.Err()
	default:
		return err
	}
}

func serveSecurePipe(ctx context.Context, name, acl string, pipe windows.Handle, handle func(context.Context, windows.Handle, *os.File)) error {
	for {
		if err := acceptSecurePipe(ctx, pipe); err != nil {
			// A client can disconnect before ConnectNamedPipe observes it.
			if !errors.Is(err, windows.ERROR_NO_DATA) {
				windows.CloseHandle(pipe)
				return err
			}
			next, err := makeSecurePipe(name, acl, false)
			windows.CloseHandle(pipe)
			if err != nil {
				return err
			}
			pipe = next
			continue
		}
		next, err := makeSecurePipe(name, acl, false)
		if err != nil {
			windows.CloseHandle(pipe)
			return err
		}
		conn := os.NewFile(uintptr(pipe), name)
		go func(pipe windows.Handle) {
			defer conn.Close()
			stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
			defer stop()
			handle(ctx, pipe, conn)
		}(pipe)
		pipe = next
	}
}

func dialSecurePipe(ctx context.Context, name string, serverPID uint32) (*os.File, error) {
	path := windows.StringToUTF16Ptr(name)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pipe, err := windows.CreateFile(path, securePipeAccess, 0, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
		if err == nil {
			var pid uint32
			if windows.GetNamedPipeServerProcessId(pipe, &pid) != nil || pid != serverPID {
				windows.CloseHandle(pipe)
				return nil, errors.New("unexpected secure desktop pipe server")
			}
			return os.NewFile(uintptr(pipe), name), nil
		}
		if err != windows.ERROR_PIPE_BUSY {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func securePipeRequest(ctx context.Context, conn *os.File, handle func(context.Context, secureRequest, func(secureResponse) error) error) {
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var req secureRequest
	if err := readSecureFrame(conn, &req); err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		var extra [1]byte
		_, _ = conn.Read(extra[:])
		cancel()
	}()
	emit := func(reply secureResponse) error {
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		return writeSecureFrame(conn, reply)
	}
	err := handle(ctx, req, emit)
	if ctx.Err() != nil {
		return
	}
	if errors.Is(err, errDesktopRestored) {
		err = emit(secureResponse{Kind: "desktopRestored"})
	} else if err != nil {
		err = emit(secureResponse{Kind: "error", Error: &secureError{Code: "requestFailed", Message: err.Error()}})
	}
	if err == nil {
		// Keep the server end open until the client consumes the terminal frame.
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		<-ctx.Done()
	}
}

func openSecureServicePipe(ctx context.Context) (io.ReadWriteCloser, error) {
	state, pid, err := querySecureService()
	if err != nil {
		return nil, err
	}
	if state != running {
		return nil, errSecureUnavailable
	}
	return dialSecurePipe(ctx, secureServicePipe, pid)
}
