package engine

import (
	"context"
	"errors"
	"sync"
)

// The human stopping a step that is running: the agent is cancelled (with what it started), and what it
// changed so far is kept on the task's work branch, to be taken in or thrown away as for any other work, or
// is thrown away at once.

// ErrNotRunning is returned when the step is not being run by this Kanbo right now.
var ErrNotRunning = errors.New("このステップは、いま実行中ではありません")

// stopper is how a running step is stopped. Asking twice is harmless: the first ask decides.
type stopper struct {
	cancel  context.CancelFunc
	mu      sync.Mutex
	asked   bool
	discard bool
}

func (s *stopper) ask(discard bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.asked {
		return
	}
	s.asked, s.discard = true, discard
	s.cancel()
}

// requested reports whether the human stopped the step, and whether its changes are to be thrown away.
func (s *stopper) requested() (asked, discard bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.asked, s.discard
}

// StopStep is the human stopping a running step. With discard its changes are thrown away; without it they
// are kept on the work branch. The step ends as failed, and the steps that need it follow the plan.
func (e *Engine) StopStep(ctx context.Context, stepID string, discard bool) error {
	v, ok := e.stops.Load(stepID)
	if !ok {
		return ErrNotRunning
	}
	v.(*stopper).ask(discard)
	return nil
}
