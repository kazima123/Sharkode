package main

import (
	"errors"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	wtsSessionInfoEx   = 25
	wtsSessionLocked   = 0
	wtsSessionUnlocked = 1
)

var wtsQuerySessionInformation = windows.NewLazySystemDLL("wtsapi32.dll").NewProc("WTSQuerySessionInformationW")

// WTSINFOEXW uses an eight-byte-aligned union and LARGE_INTEGER fields.
type wtsInfoEx struct {
	Level uint32
	_     uint32
	Data  wtsInfoExLevel1
}

type wtsInfoExLevel1 struct {
	SessionID, SessionState uint32
	SessionFlags            int32
	WinStationName          [33]uint16
	UserName                [21]uint16
	DomainName              [18]uint16
	_                       uint32
	Times                   [5]int64
	Counters                [6]uint32
}

func querySessionLock(session uint32) (bool, error) {
	var info *wtsInfoEx
	var size uint32
	ok, _, err := wtsQuerySessionInformation.Call(0, uintptr(session), wtsSessionInfoEx, uintptr(unsafe.Pointer(&info)), uintptr(unsafe.Pointer(&size)))
	if ok == 0 {
		return false, err
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(info)))
	if size < uint32(unsafe.Sizeof(*info)) || info.Level != 1 || info.Data.SessionID != session {
		return false, errors.New("invalid WTSSessionInfoEx response")
	}
	switch info.Data.SessionFlags {
	case wtsSessionLocked:
		return true, nil
	case wtsSessionUnlocked:
		return false, nil
	default:
		return false, errors.New("Windows session lock state is unknown")
	}
}

func sessionLocked(session uint32) bool {
	locked, err := querySessionLock(session)
	return err == nil && locked
}

func secureDesktopAccess(session uint32, desktop string, allowUnlocked bool) error {
	if strings.EqualFold(desktop, "Default") {
		return errDesktopRestored
	}
	if session != windows.WTSGetActiveConsoleSessionId() || (!allowUnlocked && !sessionLocked(session)) {
		return errSecureDesktop
	}
	return nil
}
