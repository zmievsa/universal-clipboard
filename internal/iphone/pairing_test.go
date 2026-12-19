package iphone

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

var (
	errLocked      = errors.New("Lockdown error: PasswordProtected")
	errTrustDialog = errors.New("Please accept the PairingDialog on the device and run pairing again!")
	errDenied      = errors.New("Lockdown error: UserDeniedPairing")
)

const unlockPrompt = "Unlock the iPhone to continue.\n"

func pairReplies(replies ...error) func() error {
	return func() error {
		reply := replies[0]
		replies = replies[1:]
		return reply
	}
}

func TestAwaitTrustAfterUnlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var prompt strings.Builder
		start := time.Now()
		err := awaitTrust(t.Context(), pairReplies(errLocked, errLocked, errTrustDialog, nil), &prompt)
		if err != nil {
			t.Fatal(err)
		}
		if prompt.String() != unlockPrompt {
			t.Errorf("prompt = %q", prompt.String())
		}
		if elapsed := time.Since(start); elapsed != 3*time.Second {
			t.Errorf("elapsed = %v", elapsed)
		}
	})
}

func TestAwaitTrustDenied(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var prompt strings.Builder
		start := time.Now()
		err := awaitTrust(t.Context(), pairReplies(errDenied), &prompt)
		if err == nil || !strings.Contains(err.Error(), "UserDeniedPairing") || !strings.Contains(err.Error(), "usbreset") {
			t.Fatalf("err = %v", err)
		}
		if prompt.Len() != 0 || time.Since(start) != 0 {
			t.Errorf("prompt = %q after %v", prompt.String(), time.Since(start))
		}
	})
}

func TestAwaitTrustCanceledWhileLocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			time.Sleep(5500 * time.Millisecond)
			cancel()
		}()
		var prompt strings.Builder
		start := time.Now()
		err := awaitTrust(ctx, func() error { return errLocked }, &prompt)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		if elapsed := time.Since(start); elapsed != 5500*time.Millisecond {
			t.Errorf("elapsed = %v", elapsed)
		}
		if prompt.String() != unlockPrompt {
			t.Errorf("prompt = %q", prompt.String())
		}
	})
}

func TestAwaitTrustSharesTimeoutAcrossUnlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		lockedUntilNearDeadline := func() error {
			if time.Since(start) < 110*time.Second {
				return errLocked
			}
			return errTrustDialog
		}
		var prompt strings.Builder
		err := awaitTrust(t.Context(), lockedUntilNearDeadline, &prompt)
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("err = %v", err)
		}
		if elapsed := time.Since(start); elapsed != 2*time.Minute {
			t.Errorf("elapsed = %v", elapsed)
		}
		if prompt.String() != unlockPrompt {
			t.Errorf("prompt = %q", prompt.String())
		}
	})
}
