//go:build windows

package main

import (
	"encoding/json"
	"errors"
	"math"
	"sync"
	"time"
	"unicode"
	"unsafe"
)

const (
	secureMove            = 1
	secureDown            = 2
	secureUp              = 4
	secureRightDown       = 8
	secureRightUp         = 16
	secureWheel           = 0x800
	secureHorizontalWheel = 0x1000
	secureAbsolute        = 0x8000 | 0x4000 | 0x2000 // ABSOLUTE | VIRTUALDESK | MOVE_NOCOALESCE
)

type secureInput struct {
	mu        sync.Mutex
	dragUntil time.Time
	dragTimer *time.Timer
}

type secureGesture struct {
	name, text   string
	enter        bool
	x, y, dx, dy float64
}

func parseSecureGesture(gesture map[string]json.RawMessage) (secureGesture, error) {
	invalid := errors.New("无效安全桌面输入。")
	if len(gesture) != 1 {
		return secureGesture{}, invalid
	}
	for name, raw := range gesture {
		g := secureGesture{name: name}
		switch name {
		case "manualKey", "manualText", "type", "autoType":
			var p struct {
				Text  string `json:"_0"`
				Enter bool   `json:"_1"`
			}
			limit := 4096
			if name == "type" || name == "autoType" {
				limit = 12000
			}
			if json.Unmarshal(raw, &p) != nil || len(p.Text) == 0 || len(p.Text) > limit {
				return secureGesture{}, invalid
			}
			if name == "manualText" {
				for _, c := range p.Text {
					if unicode.IsControl(c) {
						return secureGesture{}, invalid
					}
				}
			}
			g.text, g.enter = p.Text, p.Enter && limit == 12000
		case "padRelative":
			var p struct {
				Kind string   `json:"_0"`
				X    *float64 `json:"_1"`
				Y    *float64 `json:"_2"`
			}
			if json.Unmarshal(raw, &p) != nil || p.X == nil || p.Y == nil || math.Abs(*p.X) > 2048 || math.Abs(*p.Y) > 2048 {
				return secureGesture{}, invalid
			}
			switch p.Kind {
			case "move", "click", "double", "secondary", "wheel", "drag", "dragDown", "dragMove", "dragUp":
			default:
				return secureGesture{}, invalid
			}
			g.name, g.dx, g.dy = "relative:"+p.Kind, *p.X, *p.Y
		case "pointerMove", "click", "padDouble", "secondaryClick", "padWheel", "padDrag", "scroll", "scrollPixels":
			var p struct {
				X  *float64 `json:"_0"`
				Y  *float64 `json:"_1"`
				DX *float64 `json:"_2"`
				DY *float64 `json:"_3"`
			}
			if json.Unmarshal(raw, &p) != nil || p.X == nil || p.Y == nil || *p.X < 0 || *p.X > 1 || *p.Y < 0 || *p.Y > 1 {
				return secureGesture{}, invalid
			}
			g.x, g.y = *p.X, *p.Y
			if p.DX != nil {
				g.dx = *p.DX
			}
			if p.DY != nil {
				g.dy = *p.DY
			}
			if name == "padDrag" {
				if p.DX == nil || p.DY == nil || g.dx < 0 || g.dx > 1 || g.dy < 0 || g.dy > 1 {
					return secureGesture{}, invalid
				}
			} else {
				limit := 10.
				switch name {
				case "padWheel":
					limit = 2048
				case "scrollPixels":
					limit = 12000
				}
				if math.Abs(g.dx) > limit || g.dx != math.Trunc(g.dx) || g.dy != math.Trunc(g.dy) || math.Abs(g.dy) > 2048 {
					return secureGesture{}, invalid
				}
			}
		default:
			return secureGesture{}, invalid
		}
		return g, nil
	}
	return secureGesture{}, invalid
}

func secureSAS(key string) bool { return key == "⌃|⌥|Del" || key == "⌥|⌃|Del" }

func secureRelativePoint(sc screenContext, x, y int32, dx, dy float64) (startX, startY, endX, endY float64) {
	startX = float64(int(x)-sc.left) / float64(max(1, sc.width-1))
	startY = float64(int(y)-sc.top) / float64(max(1, sc.height-1))
	return startX, startY, max(0, min(1, startX+dx)), max(0, min(1, startY+dy))
}

func secureAbsoluteAxis(pixel, origin, size int) int32 {
	offset := max(0, min(size-1, pixel-origin))
	return int32(min(65535, (offset*65536+size-1)/size))
}

func (d *secureInput) renewDrag(session uint32, allowUnlocked bool) {
	d.dragUntil = time.Now().Add(3 * time.Second)
	if d.dragTimer != nil {
		d.dragTimer.Stop()
	}
	d.dragTimer = time.AfterFunc(3*time.Second, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.dragUntil.IsZero() || time.Now().Before(d.dragUntil) {
			return
		}
		d.dragUntil = time.Time{}
		_ = withInputDesktop(func(name string) error {
			if err := secureDesktopAccess(session, name, allowUnlocked); err != nil {
				return err
			}
			return send([]inputRecord{mouseRecord(secureUp, 0)})
		})
	})
}

func (d *secureInput) control(g secureGesture, sc screenContext, session uint32, allowUnlocked bool) error {
	switch g.name {
	case "manualKey":
		records, err := manualKeyRecords(g.text)
		if err != nil {
			return err
		}
		return send(records)
	case "manualText", "type", "autoType":
		return send(unicodeInputRecords(g.text, g.enter))
	case "relative:dragUp":
		d.dragUntil = time.Time{}
		if d.dragTimer != nil {
			d.dragTimer.Stop()
		}
		return send([]inputRecord{mouseRecord(secureUp, 0)})
	}

	var bounds [4]int
	for i := range bounds {
		value, _, _ := metric.Call(uintptr(76 + i)) // SM_X/Y/CX/CYVIRTUALSCREEN
		bounds[i] = int(int32(value))
	}
	if bounds[2] <= 0 || bounds[3] <= 0 {
		return errSecureUnavailable
	}
	move := func(x, y float64) inputRecord {
		px, py := relativePoint(sc, x, y)
		record := mouseRecord(secureMove|secureAbsolute, 0)
		*(*int32)(unsafe.Pointer(&record.Body[0])) = secureAbsoluteAxis(px, bounds[0], bounds[2])
		*(*int32)(unsafe.Pointer(&record.Body[4])) = secureAbsoluteAxis(py, bounds[1], bounds[3])
		return record
	}

	x, y, endX, endY := g.x, g.y, g.dx, g.dy
	switch g.name {
	case "relative:move", "relative:click", "relative:double", "relative:secondary", "relative:wheel", "relative:drag", "relative:dragDown", "relative:dragMove":
		var point struct{ X, Y int32 }
		if ok, _, err := user.NewProc("GetCursorPos").Call(uintptr(unsafe.Pointer(&point))); ok == 0 {
			return err
		}
		x, y, endX, endY = secureRelativePoint(sc, point.X, point.Y, g.dx, g.dy)
		if g.name != "relative:move" && (x < 0 || x > 1 || y < 0 || y > 1) {
			return errors.New("请先将指针移入目标显示器。")
		}
	}

	switch g.name {
	case "pointerMove":
		return send([]inputRecord{move(x, y)})
	case "relative:move":
		return send([]inputRecord{move(endX, endY)})
	case "click", "relative:click":
		return send([]inputRecord{move(x, y), mouseRecord(secureDown, 0), mouseRecord(secureUp, 0)})
	case "padDouble", "relative:double":
		return send([]inputRecord{move(x, y), mouseRecord(secureDown, 0), mouseRecord(secureUp, 0), mouseRecord(secureDown, 0), mouseRecord(secureUp, 0)})
	case "secondaryClick", "relative:secondary":
		return send([]inputRecord{move(x, y), mouseRecord(secureRightDown, 0), mouseRecord(secureRightUp, 0)})
	case "padWheel", "relative:wheel", "scroll", "scrollPixels":
		vertical, horizontal := int(g.dy)*3, -int(g.dx)*3
		switch g.name {
		case "scroll":
			vertical, horizontal = int(g.dx)*120, 0
		case "scrollPixels":
			vertical, horizontal = int(g.dx)*sc.height/4000, 0
		}
		records := []inputRecord{move(x, y)}
		if vertical != 0 {
			records = append(records, mouseRecord(secureWheel, uint32(int32(vertical))))
		}
		if horizontal != 0 {
			records = append(records, mouseRecord(secureHorizontalWheel, uint32(int32(horizontal))))
		}
		return send(records)
	case "padDrag", "relative:drag":
		records := []inputRecord{move(x, y), mouseRecord(secureDown, 0)}
		for i := 1; i <= 8; i++ {
			t := float64(i) / 8
			records = append(records, move(x+(endX-x)*t, y+(endY-y)*t))
		}
		return send(append(records, mouseRecord(secureUp, 0)))
	case "relative:dragDown":
		if err := send([]inputRecord{mouseRecord(secureDown, 0)}); err != nil {
			return err
		}
		d.renewDrag(session, allowUnlocked)
	case "relative:dragMove":
		if !d.dragUntil.IsZero() {
			if err := send([]inputRecord{move(endX, endY)}); err != nil {
				return err
			}
			d.renewDrag(session, allowUnlocked)
		}
	}
	return nil
}
