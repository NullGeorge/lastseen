package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// notifier is the outbound half: everything this program says, it says here.
type notifier func(ctx context.Context, text string) error

// newMux is the entire inbound surface: one path per declared monitor, one
// status page, and a health check that proves the watchdog itself is alive.
// All but the health check sit behind the same secret segment. Registering the
// names explicitly means an unknown one is a 404 from the router itself, with
// no code to get wrong.
func newMux(ctx context.Context, token string, watches *monitor, notify notifier) *http.ServeMux {
	mux := http.NewServeMux()

	for _, name := range watches.names() {
		mux.HandleFunc("/ping/"+token+"/"+name, pingHandler(ctx, name, watches, notify))
		// The daemon owns its state, so every writer asks it instead of
		// editing the file underneath the sweep loop.
		mux.HandleFunc("/mute/"+token+"/"+name, muteHandler(name, watches, true))
		mux.HandleFunc("/unmute/"+token+"/"+name, muteHandler(name, watches, false))
	}
	mux.HandleFunc("/status/"+token, func(w http.ResponseWriter, r *http.Request) {
		now := time.Now().UTC()
		if r.URL.Query().Get("format") == "json" {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			fmt.Fprint(w, statusJSON(watches, now))
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, statusPage(watches, now))
	})
	// The one path without the secret. It answers a single question — is the
	// watchdog itself up — and says nothing about what it watches, so an
	// outside watcher needs no key to avoid dying with it.
	mux.HandleFunc("/-/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		fmt.Fprint(w, "{\"ok\":true}\n")
	})
	return mux
}

func pingHandler(ctx context.Context, name string, watches *monitor, notify notifier) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := watches.ping(name, time.Now().UTC(), reportedRTT(r))
		watches.save()
		w.Write([]byte("ok\n"))

		if rec == nil || rec.Quiet {
			return
		}
		text := recoveryText(name, rec)
		if err := notify(ctx, text); err != nil {
			watches.log.Printf("send recovery for %s: %v", name, err)
		}
	}
}

// muteHandler is the only write besides a ping. It exists so the chat and the
// command line reach the same state: a mute has to take effect now, not at the
// next restart, and it must not race the loop that writes the file.
func muteHandler(name string, watches *monitor, quiet bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// A GET is what a browser or a link preview sends; muting must never
		// happen by accident.
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "post only", http.StatusMethodNotAllowed)
			return
		}

		if !quiet {
			if err := watches.unmute(name); err != nil {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			watches.save()
			fmt.Fprintf(w, "unmuted %s\n", name)
			return
		}

		quietFor, err := time.ParseDuration(r.URL.Query().Get("for"))
		if err != nil || quietFor <= 0 {
			http.Error(w, "for must be a positive duration, for example 1h", http.StatusBadRequest)
			return
		}
		until := time.Now().UTC().Add(quietFor).Truncate(time.Second)
		if err := watches.mute(name, until); err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		watches.save()
		fmt.Fprintf(w, "muted %s until %s\n", name, until.Format(time.RFC3339))
	}
}

// reportedRTT is the round trip the client measured on an earlier beat and
// chose to pass along. A missing or nonsensical value is no value: a zero
// would read as a perfect path.
func reportedRTT(r *http.Request) time.Duration {
	ms, err := strconv.Atoi(r.URL.Query().Get("rtt"))
	if err != nil || ms <= 0 {
		return 0
	}
	return time.Duration(ms) * time.Millisecond
}

// recoveryText is what "it came back" says. A monitor that keeps coming back
// is reported as one broken thing instead of another pair of messages.
func recoveryText(name string, rec *recovery) string {
	if rec.Flapping {
		return fmt.Sprintf("⚠️ %s is flapping\n%d outages in %s, average %s\nfurther pairs are suppressed until the window clears",
			name, rec.Cycles, flapWindow, rec.Average.Round(time.Second))
	}
	return fmt.Sprintf("✅ %s is back\nHeartbeat resumed after %s of silence",
		name, rec.SilentFor.Round(time.Second))
}

// statusPage answers "which of them is alive right now" in one glance, which
// is the question you have at 3am and cannot answer from the alert history.
func statusPage(watches *monitor, now time.Time) string {
	var page strings.Builder
	for _, line := range watches.report(now) {
		fmt.Fprintf(&page, "%-24s %-10s last seen %s ago (%s)",
			line.Name, line.State, line.SinceSeen.Round(time.Second),
			line.LastSeen.Format(time.RFC3339))
		if line.RTT > 0 {
			fmt.Fprintf(&page, " rtt %s", line.RTT.Round(time.Millisecond))
		}
		fmt.Fprintln(&page)
	}
	return page.String()
}

// statusEntry is the machine-readable half: enough to graph, alert on, or
// grep, without parsing a fixed-width table.
type statusEntry struct {
	Name      string `json:"name"`
	State     string `json:"state"`
	LastSeen  string `json:"last_seen"`
	SinceSeen string `json:"since_seen"`
	RTT       string `json:"rtt,omitempty"`
	Flaps     int    `json:"flaps_30m"`
}

func statusJSON(watches *monitor, now time.Time) string {
	lines := watches.report(now)
	entries := make([]statusEntry, 0, len(lines))
	for _, line := range lines {
		entry := statusEntry{
			Name:      line.Name,
			State:     line.State,
			LastSeen:  line.LastSeen.Format(time.RFC3339),
			SinceSeen: line.SinceSeen.Round(time.Second).String(),
			Flaps:     line.Flaps,
		}
		if line.RTT > 0 {
			entry.RTT = line.RTT.Round(time.Millisecond).String()
		}
		entries = append(entries, entry)
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		return "[]\n"
	}
	return string(raw) + "\n"
}

// sweep reports every monitor that has just gone quiet, one message each.
func sweep(ctx context.Context, watches *monitor, notify notifier, now time.Time) {
	due := watches.check(now)
	if len(due) == 0 {
		return
	}
	watches.save()

	for _, gone := range due {
		text := fmt.Sprintf("❌ %s is silent\nNo heartbeat for %s, tolerated %s",
			gone.Name, gone.SilentFor.Round(time.Second), tolerated(gone))
		if gone.RTT > 0 {
			text += fmt.Sprintf("\nLast reported round trip: %s", gone.RTT.Round(time.Millisecond))
		}
		if err := notify(ctx, text); err != nil {
			watches.log.Printf("send alert for %s: %v", gone.Name, err)
		}
	}
}

// tolerated renders what the monitor was allowed. A multiplier is spelled out,
// because "6m0s" next to a twelve-minute silence reads as a lie.
func tolerated(gone overdue) string {
	if gone.Misses > 1 {
		return fmt.Sprintf("%s ×%d", gone.Grace, gone.Misses)
	}
	return gone.Grace.String()
}

func watchLoop(ctx context.Context, watches *monitor, notify notifier, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		sweep(ctx, watches, notify, time.Now().UTC())
	}
}
