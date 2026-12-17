package main

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestDisplayVideoSwitchesWithinSession(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	locked := false
	var frames []string
	access := func() error {
		if locked {
			return errSecureDesktop
		}
		return nil
	}
	err := runDisplayVideoLoop(ctx, access, func() bool { return true }, func() error {
		frames = append(frames, "normal")
		if len(frames) == 1 {
			locked = true
			return errSecureDesktop
		}
		if ctx.Err() != nil {
			t.Fatal("video session was canceled during desktop switch")
		}
		return nil
	}, func() error {
		frames = append(frames, "secure", "secure")
		locked = false
		return errDesktopRestored
	})
	if err != nil || !slices.Equal(frames, []string{"normal", "secure", "secure", "normal"}) {
		t.Fatalf("one session should emit across lock and unlock: frames %v, error %v", frames, err)
	}
}

func TestDisplayVideoStopsWhenLockedWithoutService(t *testing.T) {
	locked := false
	checks := 0
	err := runDisplayVideoLoop(t.Context(), func() error {
		if locked {
			return errSecureDesktop
		}
		return nil
	}, func() bool {
		checks++
		return false
	}, func() error {
		if locked {
			t.Fatal("retried the ordinary encoder on the locked desktop")
		}
		locked = true
		return errSecureDesktop
	}, func() error {
		t.Fatal("retried video through an unavailable secure service")
		return nil
	})
	if !errors.Is(err, errSecureDesktop) || checks != 1 {
		t.Fatalf("missing service should stop capture after one probe: checks %d, error %v", checks, err)
	}
}
