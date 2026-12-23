package main

import (
	"sync"
	"time"
)

// routeEvent is the sanitized routing summary exposed by /events. It never
// carries prompt text, upstream bodies, credentials, account identifiers, or
// raw error strings.
type routeEvent struct {
	Time      time.Time `json:"time"`
	Group     string    `json:"group"`
	Intent    string    `json:"intent,omitempty"`
	Model     string    `json:"model,omitempty"`
	Provider  string    `json:"provider,omitempty"`
	Path      []string  `json:"path,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	Status    string    `json:"status"`
	ErrorCode string    `json:"error_code,omitempty"`
	Fallback  bool      `json:"fallback,omitempty"`
	Effort    string    `json:"effort,omitempty"`
}

var events = struct {
	sync.Mutex
	values []routeEvent
}{}

// recordEvent keeps the historical call shape used by older code paths.
func recordEvent(group, intent, model, status string) {
	recordRouteEvent(routeEvent{Group: group, Intent: intent, Model: model, Status: status})
}

func recordRouteEvent(ev routeEvent) {
	if ev.Time.IsZero() {
		ev.Time = time.Now().UTC()
	} else {
		ev.Time = ev.Time.UTC()
	}
	if ev.Status == "" {
		ev.Status = "failed"
	}
	if len(ev.Path) > 0 {
		ev.Path = append([]string(nil), ev.Path...)
	}
	events.Lock()
	defer events.Unlock()
	events.values = append(events.values, ev)
	if len(events.values) > 200 {
		events.values = append([]routeEvent(nil), events.values[len(events.values)-200:]...)
	}
}

func recentEvents() []routeEvent {
	events.Lock()
	defer events.Unlock()
	result := make([]routeEvent, len(events.values))
	for i := range events.values {
		result[i] = events.values[len(events.values)-1-i]
	}
	return result
}
