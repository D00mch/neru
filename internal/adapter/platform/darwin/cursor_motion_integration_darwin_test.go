//go:build integration && darwin

package darwin_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/y3owk1n/neru/internal/adapter/platform/darwin"
)

func TestSystemAdapter_WatchCursorMotion_CancelWhileMainQueueIsBlocked(t *testing.T) {
	release := darwin.BlockMainQueueForTesting()
	defer release()

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		stop, err := darwin.NewSystemAdapter().WatchCursorMotion(ctx, make(chan struct{}, 1))
		if stop != nil {
			stop()
		}

		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("watch returned %v, want the setup deadline", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled watch waited for the main queue")
	}
}
