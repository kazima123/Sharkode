package main

import (
	"errors"
	"syscall"
	"time"
	"unsafe"
)

var monitorInfo = user.NewProc("GetMonitorInfoW")
var monitorCallback = syscall.NewCallback(func(handle, dc, bounds, data uintptr) uintptr {
	var info struct {
		size       uint32
		area, work rect
		flags      uint32
		device     [32]uint16
	}
	info.size = uint32(unsafe.Sizeof(info))
	if ok, _, _ := monitorInfo.Call(handle, uintptr(unsafe.Pointer(&info))); ok != 0 {
		r := info.area
		list := (*[]monitor)(unsafe.Pointer(data))
		name := syscall.UTF16ToString(info.device[:])
		const prefix = "\\\\.\\DISPLAY"
		if len(name) > len(prefix) && name[:len(prefix)] == prefix {
			name = name[len(prefix):]
		}
		*list = append(*list, monitor{handle, "$display-" + name, info.flags&1 != 0, int(r.left), int(r.top), int(r.right - r.left), int(r.bottom - r.top)})
	}
	return 1
})

func monitors() []monitor {
	var list []monitor
	user.NewProc("EnumDisplayMonitors").Call(0, 0, monitorCallback, uintptr(unsafe.Pointer(&list)))
	return list
}
func displayGeometry(id string) (screenContext, error) {
	m, err := selectMonitor(monitors(), id)
	if err != nil {
		return screenContext{}, err
	}
	win, _, _ := foreground.Call()
	return screenContext{displayID: id, monitor: m, width: m.width, height: m.height, left: m.left, top: m.top, window: win, at: time.Now()}, nil
}

func captureDisplay(id string) ([]byte, screenContext, string, error) {
	if captureDesktopAccess() != nil {
		jpg, ctx, title, err := secureCaptureDisplay(id)
		if err == nil {
			return jpg, ctx, title, nil
		}
		if !errors.Is(err, errDesktopRestored) {
			return nil, screenContext{}, "", errSecureDesktop
		}
	}
	ctx, err := displayGeometry(id)
	if err != nil {
		return nil, ctx, "", err
	}
	return capturePixels(ctx)
}
