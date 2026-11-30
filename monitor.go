package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// A monitor that dies and comes back every few minutes is not a series of
// incidents, it is one broken thing. These two numbers decide when that is the
// honest reading: flapLimit recoveries inside flapWindow.
const (
	flapWindow = 30 * time.Minute
	flapLimit  = 3
)

// policy is how one monitor is judged.
type policy struct {
	// Grace is the silence that counts as one missed beat.
	grace time.Duration
	// Misses is how many of those are tolerated before anyone is told.
	misses int
	// Beats is how many check-ins prove the monitor is really back.
	beats int
}

// limit is the silence that makes a monitor overdue: one grace per miss.
func (p policy) limit() time.Duration {
	misses := p.misses
	if misses < 1 {
		misses = 1
	}
	return p.grace * time.Duration(misses)
}

// proof is how many beats end an outage.
func (p policy) proof() int {
	if p.beats < 1 {
		return 1
	}
	return p.beats
}

// flap is one recovery: when it happened and how long the silence it ended
// lasted, which is what makes an average worth printing.
type flap struct {
	At     time.Time `json:"at"`
	Silent Duration  `json:"silent"`
}

// watch is one thing being watched: when it last checked in, whether its
// silence has already been reported, and what its recent history says.
type watch struct {
	LastSeen time.Time `json:"last_seen"`
	Alerted  bool      `json:"alerted"`
	// Beats counts check-ins that arrived while an alert was outstanding, so
	// that on a flaky link the second one is what ends the outage.
	Beats int `json:"beats,omitempty"`
	// RTT is what the client reported on its last beat. lastseen cannot
	// measure it: the ping travels one way, and the server end of a request
	// says nothing about the path that carried it.
	RTT Duration `json:"rtt,omitempty"`
	// Flaps are the recoveries inside the flap window.
	Flaps []flap `json:"flaps,omitempty"`
	// Flapping is set while the window holds enough of them; FlapNotified
	// once the one message about it has gone out.
	Flapping     bool `json:"flapping,omitempty"`
	FlapNotified bool `json:"flap_notified,omitempty"`
	// MuteUntil suppresses every message about this monitor until then. It
	// lives with the runtime state rather than the config so that muting is a
	// command, and takes effect without a restart in the middle of a window.
	MuteUntil *time.Time `json:"mute_until,omitempty"`
}

// muted reports whether the operator has asked for quiet.
func (w *watch) muted(now time.Time) bool {
	return w.MuteUntil != nil && now.Before(*w.MuteUntil)
}

// refreshFlap ages the window out and derives the flap flag from what is left:
// enough recoveries inside half an hour is one broken link, fewer is a run of
// unlucky ones.
func (w *watch) refreshFlap(now time.Time) {
	kept := make([]flap, 0, len(w.Flaps))
	for _, f := range w.Flaps {
		if now.Sub(f.At) <= flapWindow {
			kept = append(kept, f)
		}
	}
	w.Flaps = kept
	if len(w.Flaps) >= flapLimit {
		w.Flapping = true
		return
	}
	w.Flapping = false
	w.FlapNotified = false
}

// averageSilence is the mean outage in the window: the number that tells an
// operator whether this is a twitch or a dying link.
func averageSilence(flaps []flap) time.Duration {
	if len(flaps) == 0 {
		return 0
	}
	var total time.Duration
	for _, f := range flaps {
		total += time.Duration(f.Silent)
	}
	return total / time.Duration(len(flaps))
}

// monitor is the dead-man switch for every declared name. The decisions live
// here, apart from HTTP and Telegram, so they can be tested without a clock,
// a socket or a bot token.
type monitor struct {
	mu        sync.Mutex
	policies  map[string]policy
	statePath string
	watches   map[string]*watch
	log       *log.Logger
}

// policyFor is how one name is judged. A name with no entry falls back to the
// longest declared grace and the plainest tolerances, so a missing label is
// never louder than a missing heartbeat.
func (m *monitor) policyFor(name string) policy {
	if p, ok := m.policies[name]; ok && p.grace > 0 {
		return p
	}
	var longest policy
	for _, p := range m.policies {
		if p.grace > longest.grace {
			longest = p
		}
	}
	return policy{grace: longest.grace, misses: 1, beats: 1}
}

// newMonitor arms every declared name at start. A name that has never checked
// in still gets reported after its limit: a client that died before its first
// ping is exactly the case a watchdog must not miss.
func newMonitor(names []string, policies map[string]policy, statePath string, now time.Time, logger *log.Logger) (*monitor, error) {
	if len(names) == 0 {
		return nil, fmt.Errorf("no monitors declared")
	}
	if logger == nil {
		logger = log.Default()
	}

	m := &monitor{
		policies:  policies,
		statePath: statePath,
		watches:   make(map[string]*watch, len(names)),
		log:       logger,
	}
	stored, err := m.load()
	if err != nil {
		return nil, err
	}

	for _, name := range names {
		if previous, ok := stored[name]; ok {
			m.watches[name] = previous
			continue
		}
		m.watches[name] = &watch{LastSeen: now}
	}
	return m, nil
}

// names returns the declared monitors in a stable order, which keeps the
// status page and the tests from depending on map iteration.
func (m *monitor) names() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sortedLocked()
}

// recovery is what a beat that ends an outage means to the operator.
type recovery struct {
	SilentFor time.Duration
	// Quiet means the outage ended but there is nothing to say: it happened
	// inside a flap the operator has already been told about.
	Quiet bool
	// Flapping means this recovery is one of many, and the count is the story
	// rather than the event.
	Flapping bool
	Cycles   int
	Average  time.Duration
}

// ping records a check-in. It returns what to say about it, or nil when there
// is nothing: a beat during an outage is not yet proof, and a beat while
// quiet is not news.
func (m *monitor) ping(name string, now time.Time, rtt time.Duration) *recovery {
	m.mu.Lock()
	defer m.mu.Unlock()

	state, ok := m.watches[name]
	if !ok {
		return nil
	}
	pol := m.policyFor(name)
	silentFor := now.Sub(state.LastSeen)

	state.LastSeen = now
	if rtt > 0 {
		state.RTT = Duration(rtt)
	}
	if !state.Alerted {
		state.Beats = 0
		return nil
	}

	state.Beats++
	if state.muted(now) {
		// The operator asked not to hear about this monitor. The outage still
		// ends here, silently.
		state.Alerted, state.Beats = false, 0
		return nil
	}
	if state.Beats < pol.proof() {
		return nil
	}

	state.Alerted, state.Beats = false, 0
	state.Flaps = append(state.Flaps, flap{At: now, Silent: Duration(silentFor)})
	state.refreshFlap(now)
	if !state.Flapping {
		return &recovery{SilentFor: silentFor}
	}

	rec := &recovery{
		SilentFor: silentFor,
		Flapping:  true,
		Cycles:    len(state.Flaps),
		Average:   averageSilence(state.Flaps),
	}
	// One message per flap, not one per cycle: that is the whole point.
	rec.Quiet = state.FlapNotified
	state.FlapNotified = true
	return rec
}

// mute stops the messages about one monitor until then. It touches the runtime
// state, not the config: muting is something done during an incident, not a
// deployment, and it must take effect without restarting the watchdog.
func (m *monitor) mute(name string, until time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	state, ok := m.watches[name]
	if !ok {
		return fmt.Errorf("%q is not a monitor", name)
	}
	state.MuteUntil = &until
	return nil
}

// unmute ends the quiet, whether or not it expired on its own.
func (m *monitor) unmute(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	state, ok := m.watches[name]
	if !ok {
		return fmt.Errorf("%q is not a monitor", name)
	}
	state.MuteUntil = nil
	return nil
}

// overdue is one monitor whose silence has just crossed its limit.
type overdue struct {
	Name      string
	SilentFor time.Duration
	// Grace and Misses are what this monitor was allowed, so the alert can say
	// what was exceeded rather than what some other monitor tolerates.
	Grace  time.Duration
	Misses int
	// RTT is the last round trip the client reported, zero when it reports
	// none.
	RTT time.Duration
}

// check reports the monitors that have just gone quiet. Each outage is
// reported exactly once: an alert that repeats every tick is one you learn to
// ignore, and then it is worth nothing when it matters.
func (m *monitor) check(now time.Time) []overdue {
	m.mu.Lock()
	defer m.mu.Unlock()

	var due []overdue
	for _, name := range m.sortedLocked() {
		state := m.watches[name]
		state.refreshFlap(now)
		pol := m.policyFor(name)
		if state.muted(now) || state.Alerted {
			continue
		}
		silentFor := now.Sub(state.LastSeen)
		if silentFor <= pol.limit() {
			continue
		}
		state.Alerted = true
		state.Beats = 0
		// Inside a flap the pairs of messages are the noise this mechanism
		// exists to remove: the summary went out when the window filled.
		if state.Flapping {
			m.log.Printf("%s went silent again inside a flap window; no alert", name)
			continue
		}
		due = append(due, overdue{
			Name:      name,
			SilentFor: silentFor,
			Grace:     pol.grace,
			Misses:    pol.misses,
			RTT:       time.Duration(state.RTT),
		})
	}
	return due
}

// report is one line per monitor for the status page.
type report struct {
	Name      string
	State     string
	Silent    bool
	LastSeen  time.Time
	SinceSeen time.Duration
	RTT       time.Duration
	Flaps     int
}

// stateFor names what the operator is looking at. The order is the point: an
// outstanding alarm outranks a recent flap, and both outrank the "quiet for a
// while" that is not yet news.
func (m *monitor) stateFor(name string, state *watch, now time.Time) string {
	pol := m.policyFor(name)
	since := now.Sub(state.LastSeen)
	switch {
	case state.muted(now):
		return "muted"
	case since > pol.limit():
		return "silent"
	case state.Alerted:
		return "recovering"
	case state.Flapping:
		return "flapping"
	case since > pol.grace:
		return "degraded"
	default:
		return "ok"
	}
}

func (m *monitor) report(now time.Time) []report {
	m.mu.Lock()
	defer m.mu.Unlock()

	lines := make([]report, 0, len(m.watches))
	for _, name := range m.sortedLocked() {
		state := m.watches[name]
		state.refreshFlap(now)
		current := m.stateFor(name, state, now)
		lines = append(lines, report{
			Name:      name,
			State:     current,
			Silent:    current == "silent",
			LastSeen:  state.LastSeen,
			SinceSeen: now.Sub(state.LastSeen),
			RTT:       time.Duration(state.RTT),
			Flaps:     len(state.Flaps),
		})
	}
	return lines
}

func (m *monitor) sortedLocked() []string {
	ordered := make([]string, 0, len(m.watches))
	for name := range m.watches {
		ordered = append(ordered, name)
	}
	sort.Strings(ordered)
	return ordered
}

// load reads the persisted map. A missing file is a first start, not a
// failure; anything else is refused rather than silently treated as empty,
// because starting from scratch would re-alert about outages already sent.
func (m *monitor) load() (map[string]*watch, error) {
	raw, err := os.ReadFile(m.statePath)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]*watch{}, nil
		}
		return nil, fmt.Errorf("read state: %w", err)
	}

	stored := map[string]*watch{}
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, fmt.Errorf("parse state %s: %w", m.statePath, err)
	}
	return stored, nil
}

func (m *monitor) save() {
	m.mu.Lock()
	raw, err := json.Marshal(m.watches)
	m.mu.Unlock()
	if err != nil {
		m.log.Printf("encode state: %v", err)
		return
	}

	if dir := filepath.Dir(m.statePath); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			m.log.Printf("create state directory: %v", err)
			return
		}
	}
	if err := os.WriteFile(m.statePath, raw, 0o600); err != nil {
		m.log.Printf("write state: %v", err)
	}
}
