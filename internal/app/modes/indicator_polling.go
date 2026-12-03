package modes

import (
	"context"
	"image"
	"time"

	"go.uber.org/zap"

	"github.com/y3owk1n/neru/internal/app/services/stickyindicator"
	"github.com/y3owk1n/neru/internal/domain"
	"github.com/y3owk1n/neru/internal/ports"
)

const (
	indicatorPollInterval     = 16 * time.Millisecond
	indicatorPollTimeout      = 100 * time.Millisecond
	indicatorFallbackInterval = 250 * time.Millisecond
)

// startIndicatorPolling starts a goroutine that polls the cursor position and
// updates the mode indicator and sticky modifiers indicator overlays.
// It is shared by all navigation modes.
func (h *handlerState) startIndicatorPolling(mode domain.Mode) {
	// If polling is already active, do not start another goroutine.
	if h.indicatorCancel != nil {
		h.refreshIndicators()

		return
	}

	// All callers hold h.mu, so handlerState methods are callable directly.
	if h.config == nil || !h.shouldPollCursorOverlays(mode) {
		return
	}
	// Size the indicators before the goroutine draws. Grid and recursive-grid
	// manage their own windows and skip the manager's resize, so these could
	// still be sized for a different monitor.
	h.resizeIndicators()

	ctx, cancel := context.WithCancel(h.ctx)
	h.indicatorCancel = cancel
	h.indicatorDoneCh = make(chan struct{})

	watcher, _ := h.system.(ports.CursorMotionWatcher)
	if watcher != nil {
		h.indicatorRefresh = make(chan struct{}, 1)
	}

	go h.outer.runIndicatorPolling(ctx, watcher, h.indicatorRefresh, h.indicatorDoneCh)
}

// refreshIndicators wakes an event-driven follower for a change that need not
// move the cursor. Caller holds h.mu. A pending refresh covers every change.
func (h *handlerState) refreshIndicators() {
	select {
	case h.indicatorRefresh <- struct{}{}:
	default:
	}
}

func (h *Handler) runIndicatorPolling(
	ctx context.Context,
	watcher ports.CursorMotionWatcher,
	refresh chan struct{},
	done chan struct{},
) {
	defer close(done)

	if watcher != nil {
		stop, err := watcher.WatchCursorMotion(ctx, refresh)
		if err != nil {
			if ctx.Err() != nil {
				return
			}

			h.logger.Warn("Cursor motion observation unavailable, using polling", zap.Error(err))

			refresh = nil
		} else {
			defer stop()
		}
	}

	timer := time.NewTimer(indicatorPollInterval)
	defer timer.Stop()

	var (
		wake      <-chan struct{}
		nextFrame time.Time
	)

	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
			// Follow the first move immediately. During a burst, wait for
			// the next frame and leave further notifications buffered.
			if delay := time.Until(nextFrame); delay > 0 {
				timer.Reset(delay)

				wake = nil

				continue
			}
		case <-timer.C:
		}

		if ctx.Err() != nil {
			return
		}

		select {
		case <-refresh:
		default:
		}

		nextFrame = time.Now().Add(indicatorPollInterval)
		if drawn := h.pollIndicatorsOnce(ctx); drawn && refresh != nil {
			wake = refresh

			timer.Reset(indicatorFallbackInterval)
		} else {
			// Retry a contended or resize-only frame promptly. This is
			// also the regular polling cadence on a backend without events.
			wake = nil

			timer.Reset(time.Until(nextFrame))
		}
	}
}

// indicatorSnapshot is what one tick decides to draw, read under h.mu.
type indicatorSnapshot struct {
	showModeIndicator  bool
	stickyEnabled      bool
	stickyActive       bool
	stickySymbols      string
	showVirtualPointer bool
	stickyPoint        image.Point
}

// indicatorTickPlan is what one tick decided to do. It is computed under h.mu
// and executed by pollIndicatorsOnce after the lock is released, so a draw is
// never made while the handler's lock is held.
type indicatorTickPlan struct {
	// resizeIndicators means the screen bounds changed under the cursor.
	// Resize the indicator overlays instead of drawing, and let the next tick
	// work from the updated bounds.
	resizeIndicators bool

	snap indicatorSnapshot
}

// pollIndicatorsOnce runs one tick. It reads the cursor, computes a plan under the
// lock, then executes it with the lock released. Skipped entirely when the lock
// is contended.
func (h *Handler) pollIndicatorsOnce(ctx context.Context) bool {
	reqCtx, reqCancel := context.WithTimeout(ctx, indicatorPollTimeout)
	cursorX, cursorY, err := h.modeIndicatorService.GetCursorPosition(reqCtx)

	reqCancel()

	if err != nil {
		return false
	}

	plan, ok := h.planIndicatorTick(ctx, cursorX, cursorY)
	if !ok {
		return false
	}

	if plan.resizeIndicators {
		h.resizeIndicators()

		return false
	}

	h.drawIndicators(plan.snap, cursorX, cursorY)

	// Re-hide the system cursor if macOS revealed it (e.g. right-click menu,
	// Mission Control). Rate-limited to ~2 Hz.
	h.rehideSystemCursor()

	// Flush atomically so no intermediate state shows between overlay updates.
	if h.overlayPort != nil {
		h.overlayPort.Flush()
	}

	return true
}

// planIndicatorTick computes what this tick should do. It takes and releases
// h.mu itself. The caller executes the returned plan with the lock free.
//
// TryLock, not Lock, because stopIndicatorPolling runs while h.mu is held and blocks
// on indicatorDoneCh, so waiting here would deadlock. A contended tick is just
// skipped, reported as ok == false.
func (h *Handler) planIndicatorTick(
	ctx context.Context,
	cursorX, cursorY int,
) (indicatorTickPlan, bool) {
	if !h.mu.TryLock() {
		return indicatorTickPlan{}, false
	}
	defer h.mu.Unlock()

	if !image.Pt(cursorX, cursorY).In(h.screenBounds) && h.system != nil &&
		h.adoptChangedScreenBounds(ctx) {
		return indicatorTickPlan{resizeIndicators: true}, true
	}

	return indicatorTickPlan{snap: h.snapshotIndicators(cursorX, cursorY)}, true
}

// snapshotIndicators reads everything one tick's draw needs. Caller must hold
// h.mu.
func (h *handlerState) snapshotIndicators(cursorX, cursorY int) indicatorSnapshot {
	snap := indicatorSnapshot{
		showModeIndicator:  h.modeIndicatorEnabled(h.appState.CurrentMode()),
		stickyEnabled:      h.stickyModifiersEnabled(),
		showVirtualPointer: h.shouldShowCursorFollowingVirtualPointer(),
	}

	// Active means there is something to show: modifiers held, and symbols to
	// draw for them. Deciding it here keeps the draw reading one flag.
	if mods := h.stickyModifiers(); mods != 0 {
		snap.stickySymbols = stickyindicator.ModifierSymbolsString(mods)
		snap.stickyActive = snap.stickySymbols != ""
	}

	snap.stickyPoint = h.stickyIndicatorAnchor(image.Pt(cursorX, cursorY))

	return snap
}

// adoptChangedScreenBounds re-reads the screen bounds and records them when
// they changed, reporting whether they did. Caller must hold h.mu. The overlay
// resize that must follow happens after the lock is released.
func (h *handlerState) adoptChangedScreenBounds(ctx context.Context) bool {
	boundsCtx, boundsCancel := context.WithTimeout(ctx, indicatorPollTimeout)
	newBounds, boundsErr := h.system.ScreenBounds(boundsCtx)

	boundsCancel()

	if boundsErr != nil || newBounds == h.screenBounds {
		return false
	}

	h.setScreenBounds(newBounds)

	return true
}

// resizeIndicators sizes each indicator to the active screen.
//
// The polling goroutine calls it with h.mu released, from the plan a tick
// computed. startIndicatorPolling calls it once before the goroutine starts,
// under the lock every mode activation already holds, as it always has. The
// resize dispatches to the main queue on macOS and is a no-op where an
// indicator has no window of its own.
func (h *handlerState) resizeIndicators() {
	h.modeIndicatorService.ResizeToActiveScreen()
	h.stickyIndicatorService.ResizeToActiveScreen()
	h.virtualPointerService.ResizeToActiveScreen()
}

// drawIndicators shows, draws or hides each indicator from one snapshot. It
// runs with h.mu released, because everything it needs is in the snapshot.
// The indicators take absolute global coordinates. The backend clamps them to
// the active display.
func (h *Handler) drawIndicators(snap indicatorSnapshot, cursorX, cursorY int) {
	if snap.showModeIndicator {
		h.modeIndicatorService.Show()
		h.modeIndicatorService.UpdateIndicatorPosition(cursorX, cursorY)
	} else {
		h.modeIndicatorService.Hide()
	}

	if snap.stickyEnabled {
		if snap.stickyActive {
			h.stickyIndicatorService.Show()
			h.stickyIndicatorService.UpdateIndicatorPosition(
				snap.stickyPoint.X,
				snap.stickyPoint.Y,
				snap.stickySymbols,
			)
		} else {
			h.stickyIndicatorService.Hide()
		}
	}

	if snap.showVirtualPointer {
		h.virtualPointerService.Show()
		h.virtualPointerService.UpdateIndicatorPosition(cursorX, cursorY)
	} else {
		h.virtualPointerService.Hide()
	}
}

// stopIndicatorPolling stops the indicator polling goroutine and cleans up
// both mode indicator and sticky modifiers indicator overlays.
func (h *handlerState) stopIndicatorPolling() {
	if h.indicatorCancel != nil {
		h.indicatorCancel()
		<-h.indicatorDoneCh
		h.indicatorCancel = nil
		h.indicatorDoneCh = nil
		h.indicatorRefresh = nil
	}
	// Hide the indicators AFTER the goroutine has fully stopped, so a late
	// draw dispatched by the last tick cannot put one back on screen.
	h.modeIndicatorService.Hide()
	h.stickyIndicatorService.Hide()

	// The virtual pointer stands in for the system cursor rather than for a
	// mode, so it outlives polling whenever the cursor is still hidden.
	// All callers hold h.mu, so handlerState methods are callable directly.
	if !h.shouldShowCursorFollowingVirtualPointer() {
		h.hideCursorFollowingVirtualPointer()
	}
}

func (h *handlerState) modeIndicatorEnabled(mode domain.Mode) bool {
	if h.config == nil {
		return false
	}

	switch mode {
	case domain.ModeIdle:
		return false
	case domain.ModeScroll:
		return h.config.ModeIndicator.Scroll.Enabled
	case domain.ModeHints:
		return h.config.ModeIndicator.Hints.Enabled
	case domain.ModeGrid:
		return h.config.ModeIndicator.Grid.Enabled
	case domain.ModeRecursiveGrid:
		return h.config.ModeIndicator.RecursiveGrid.Enabled
	case domain.ModeBisect:
		return h.config.ModeIndicator.Bisect.Enabled
	case domain.ModeMonitorSelect:
		return h.config.ModeIndicator.MonitorSelect.Enabled
	case domain.ModeVim:
		return h.config.ModeIndicator.Vim.Enabled
	case domain.ModeCustom:
		// A declared mode has no enabled flag. Its indicator is shown when it
		// was given text, and an undeclared name reads the zero value.
		return h.config.Modes[h.appState.CustomModeName()].Indicator != ""
	default:
		return false
	}
}

// stickyIndicatorAnchor reports where the sticky-modifier indicator should
// sit. A mode that tracks a selection anchors it there rather than to the
// cursor, so the indicator follows what the user is aiming at. Every other
// mode, and a mode whose cursor is already on its selection, anchors to the
// cursor.
func (h *handlerState) stickyIndicatorAnchor(cursorPoint image.Point) image.Point {
	tracker, ok := activeModeExtension[selectionTracker](h)
	if !ok {
		return cursorPoint
	}

	anchor, anchored := tracker.SelectionAnchor()
	if !anchored {
		return cursorPoint
	}

	return anchor
}
