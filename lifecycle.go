package main

import "time"

// The page reports in once a second. Browsers slow hidden windows down to once a
// minute, hence the long idle limit; a closing window also says goodbye.
const (
	idleLimit = 3 * time.Minute
	byeLimit  = 4 * time.Second
)

func (a *App) awake() {
	a.mu.Lock()
	a.lastSeen, a.bye = time.Now(), false
	a.mu.Unlock()
}

func (a *App) goodbye() {
	a.mu.Lock()
	a.lastSeen, a.bye = time.Now(), true
	a.mu.Unlock()
}

// windowClosed reports whether the window is gone and no file is still arriving.
func (a *App) windowClosed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, t := range a.in {
		if t.busy > 0 {
			return false
		}
	}
	limit := idleLimit
	if a.bye {
		limit = byeLimit
	}
	return time.Since(a.lastSeen) > limit
}
