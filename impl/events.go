package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"net/http"
	"reflect"
	"time"
)

const heartbeat = 30 * time.Second

// Only wakeups are queued. A slow reader catches up from its last delivered
// projection, never from a queue of potentially private actions.
func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Called under mu after a commit, or with nil to stop streams on storage failure.
func (a *App) notify(previous *Database) {
	wake(a.reschedule)
	if len(a.streams) == 0 {
		return
	}
	recheck := previous == nil || !maps.Equal(previous.Sessions, a.db.Sessions)
	changed := make(map[string]bool)
	for ch, code := range a.streams {
		if _, checked := changed[code]; !checked && !recheck {
			changed[code] = !reflect.DeepEqual(previous.Matches[code], a.db.Matches[code])
		}
		if recheck || changed[code] {
			wake(ch)
		}
	}
}

// Recompute the nearest deadline after commits (including starts and debug
// skips). The timer also covers matches without a single connected player.
func (a *App) schedule(ctx context.Context) {
	for ctx.Err() == nil {
		a.mu.Lock()
		now := a.now()
		if a.unavailable || a.tickAt(now) != nil {
			a.mu.Unlock()
			log.Print("Game clock stopped: storage unavailable")
			return
		}
		var next time.Time
		for _, m := range a.db.Matches {
			if m.Status == "active" || m.Status == "paused" {
				if t := m.boundary(m.Day + 1); next.IsZero() || t.Before(next) {
					next = t
				}
			}
		}
		a.mu.Unlock()
		var deadline <-chan time.Time
		if !next.IsZero() {
			deadline = time.After(next.Sub(a.now()))
		}
		select {
		case <-ctx.Done():
			return
		case <-deadline:
		case <-a.reschedule:
		}
	}
}

// Diff only authorized views. The countdown is local; changing time alone
// must never turn a hidden action into an observable notification.
func viewEvent(old *View, v View) (string, any) {
	if old == nil || (old.You == nil) != (v.You == nil) || (v.You != nil && old.You.ID != v.You.ID) ||
		len(old.PublicEvents) > len(v.PublicEvents) || len(old.PrivateEvents) > len(v.PrivateEvents) {
		return "snapshot", v
	}
	patch := make(map[string]any)
	if len(v.PublicEvents) > len(old.PublicEvents) {
		patch["appendPublic"] = v.PublicEvents[len(old.PublicEvents):]
	}
	if len(v.PrivateEvents) > len(old.PrivateEvents) {
		patch["appendPrivate"] = v.PrivateEvents[len(old.PrivateEvents):]
	}
	if len(old.Players) != len(v.Players) {
		patch["players"] = v.Players
	} else {
		var changed []PublicTank
		for i, p := range v.Players {
			if old.Players[i].ID != p.ID {
				patch["players"] = v.Players
				changed = nil
				break
			}
			if old.Players[i] != p {
				changed = append(changed, p)
			}
		}
		if len(changed) > 0 {
			patch["changedPlayers"] = changed
		}
	}
	if !reflect.DeepEqual(old.You, v.You) {
		patch["you"] = v.You
	}
	if !reflect.DeepEqual(old.Jury, v.Jury) {
		patch["jury"] = v.Jury
	}
	if len(v.JuryHistory) > len(old.JuryHistory) {
		patch["appendJuryHistory"] = v.JuryHistory[len(old.JuryHistory):]
	} else if len(v.JuryHistory) < len(old.JuryHistory) {
		patch["juryHistory"] = v.JuryHistory
	}
	if old.Status != v.Status || old.Day != v.Day || !reflect.DeepEqual(old.NextBoundary, v.NextBoundary) {
		patch["status"], patch["day"], patch["preparing"] = v.Status, v.Day, v.Preparing
		patch["nextBoundary"], patch["remainingSeconds"] = v.NextBoundary, v.RemainingSeconds
		patch["size"], patch["boardSize"], patch["rollover"] = v.Size, v.BoardSize, v.Rollover
		patch["winnerId"] = v.WinnerID
	}
	if old.HostID != v.HostID {
		patch["hostId"] = v.HostID
	}
	if old.CanSkipDay != v.CanSkipDay {
		patch["canSkipDay"] = v.CanSkipDay
	}
	if old.RecommendedSide != v.RecommendedSide {
		patch["recommendedSide"] = v.RecommendedSide
	}
	if len(patch) == 0 {
		return "", nil
	}
	return "update", patch
}

func sendEvent(w http.ResponseWriter, kind string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	controller := http.NewResponseController(w)
	if err := controller.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, data); err != nil {
		return err
	}
	if err := controller.Flush(); err != nil {
		return err
	}
	return controller.SetWriteDeadline(time.Time{})
}

func (a *App) events(w http.ResponseWriter, r *http.Request) {
	code := cleanCode(r.URL.Query().Get("code"))
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	wakeups := make(chan struct{}, 1)
	v, status := a.currentView(r, code, wakeups)
	defer func() {
		a.mu.Lock()
		delete(a.streams, wakeups)
		a.mu.Unlock()
	}()
	ticker := time.NewTicker(heartbeat)
	defer ticker.Stop()
	var last *View
	var ping bool
	for r.Context().Err() == nil {
		if status != 200 {
			// EventSource does not expose HTTP error status to JavaScript.
			_ = sendEvent(w, "unavailable", status)
			return
		}
		kind, payload := viewEvent(last, v)
		if kind != "" {
			if sendEvent(w, kind, payload) != nil {
				return
			}
			copy := v
			last = &copy
		} else if ping && sendEvent(w, "heartbeat", nil) != nil {
			return
		}
		if v.Status == "finished" || v.Status == "cancelled" {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			ping = true
		case <-wakeups:
			ping = false
		}
		// Reauthorize on every wakeup and heartbeat, including cookie expiry.
		v, status = a.currentView(r, code, nil)
	}
}
