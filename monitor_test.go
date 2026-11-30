package main

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func quiet() *log.Logger { return log.New(io.Discard, "", 0) }

// uniform is the per-name policy table for tests that do not care about the
// difference: every name gets the same grace and the plain tolerances.
func uniform(grace time.Duration, names ...string) map[string]policy {
	out := make(map[string]policy, len(names))
	for _, name := range names {
		out[name] = policy{grace: grace, misses: 1, beats: 1}
	}
	return out
}

// withPolicy is one grace, a chosen patience, and the same for every name.
func withPolicy(grace time.Duration, misses, beats int, names ...string) map[string]policy {
	out := make(map[string]policy, len(names))
	for _, name := range names {
		out[name] = policy{grace: grace, misses: misses, beats: beats}
	}
	return out
}

var start = time.Date(2026, 8, 21, 9, 0, 0, 0, time.UTC)

func newTestMonitor(t *testing.T, names ...string) *monitor {
	t.Helper()
	m, err := newMonitor(names, uniform(15*time.Minute, names...), filepath.Join(t.TempDir(), "state.json"), start, quiet())
	if err != nil {
		t.Fatalf("newMonitor: %v", err)
	}
	return m
}

// The point of a dead-man switch is that it fires once. Repeating every tick
// trains you to ignore it, and then it is worth nothing when it matters.
func TestSilenceAlertsOncePerOutage(t *testing.T) {
	m := newTestMonitor(t, "atsos")

	if due := m.check(start.Add(15 * time.Minute)); len(due) != 0 {
		t.Fatalf("alerted at the grace boundary, which is not yet overdue: %+v", due)
	}

	due := m.check(start.Add(16 * time.Minute))
	if len(due) != 1 || due[0].Name != "atsos" || due[0].SilentFor != 16*time.Minute {
		t.Fatalf("first alert = %+v, want one for atsos after 16m", due)
	}

	for _, minutes := range []int{17, 30, 240} {
		if repeated := m.check(start.Add(time.Duration(minutes) * time.Minute)); len(repeated) != 0 {
			t.Fatalf("alerted again at %dm: one outage must produce one alert", minutes)
		}
	}
}

// Each monitor keeps its own clock. One noisy neighbour must not mask another
// going quiet, which is the whole reason for having several in one process.
func TestMonitorsAreIndependent(t *testing.T) {
	m := newTestMonitor(t, "atsos", "nas", "backup")

	// atsos keeps checking in, nas does not, backup never has.
	for minutes := 5; minutes <= 30; minutes += 5 {
		m.ping("atsos", start.Add(time.Duration(minutes)*time.Minute), 0)
	}
	m.ping("nas", start.Add(2*time.Minute), 0)

	due := m.check(start.Add(30 * time.Minute))
	if len(due) != 2 {
		t.Fatalf("alerts = %+v, want nas and backup", due)
	}
	if due[0].Name != "backup" || due[1].Name != "nas" {
		t.Errorf("alerts = %+v, want them sorted: backup then nas", due)
	}
	if due[1].SilentFor != 28*time.Minute {
		t.Errorf("nas silent for %s, want 28m measured from its own last ping", due[1].SilentFor)
	}
}

// A client that dies before it ever checks in is exactly the case a watchdog
// must not miss, so a declared name is armed from start-up.
func TestDeclaredButNeverSeenIsReported(t *testing.T) {
	m := newTestMonitor(t, "backup")

	if due := m.check(start.Add(16 * time.Minute)); len(due) != 1 || due[0].Name != "backup" {
		t.Fatalf("alerts = %+v, want backup reported despite never checking in", due)
	}
}

func TestPingClearsTheAlertAndReportsRecovery(t *testing.T) {
	m := newTestMonitor(t, "atsos")

	if due := m.check(start.Add(20 * time.Minute)); len(due) != 1 {
		t.Fatalf("expected an alert, got %+v", due)
	}

	rec := m.ping("atsos", start.Add(25*time.Minute), 0)
	if rec == nil {
		t.Fatal("a ping after an alert must report recovery")
	}
	if rec.SilentFor != 25*time.Minute {
		t.Errorf("silence reported as %s, want 25m", rec.SilentFor)
	}

	if due := m.check(start.Add(30 * time.Minute)); len(due) != 0 {
		t.Fatalf("alerted right after recovery: %+v", due)
	}
	if due := m.check(start.Add(41 * time.Minute)); len(due) != 1 {
		t.Fatal("a second outage must alert again")
	}
}

// An unknown name must change nothing. The router answers 404 for it, and
// even if it did not, the state must not grow a monitor nobody declared.
func TestPingForAnUndeclaredNameIsIgnored(t *testing.T) {
	m := newTestMonitor(t, "atsos")

	if rec := m.ping("intruder", start.Add(time.Minute), 0); rec != nil {
		t.Error("an undeclared name reported a recovery")
	}
	if got := m.names(); len(got) != 1 || got[0] != "atsos" {
		t.Errorf("monitors = %v, want only the declared one", got)
	}
}

// Restarting the watchdog must neither forget an outstanding alert nor repeat
// it, and must not resurrect a monitor that is no longer declared.
func TestStateSurvivesRestart(t *testing.T) {
	m := newTestMonitor(t, "atsos", "nas")
	m.ping("nas", start.Add(time.Minute), 0)
	if due := m.check(start.Add(20 * time.Minute)); len(due) != 2 {
		t.Fatalf("expected both to alert, got %+v", due)
	}
	m.save()

	restarted, err := newMonitor([]string{"atsos"}, uniform(15*time.Minute, "atsos"), m.statePath, start.Add(21*time.Minute), quiet())
	if err != nil {
		t.Fatalf("newMonitor after restart: %v", err)
	}
	if got := restarted.names(); len(got) != 1 || got[0] != "atsos" {
		t.Fatalf("monitors after restart = %v, want only atsos: nas was dropped from the flags", got)
	}
	if due := restarted.check(start.Add(25 * time.Minute)); len(due) != 0 {
		t.Errorf("a restart re-alerted about an outage already sent: %+v", due)
	}

	rec := restarted.ping("atsos", start.Add(26*time.Minute), 0)
	if rec == nil {
		t.Error("the outstanding alert was lost across the restart")
	}
}

// A newly declared monitor joins an existing state file without disturbing
// the others, which is what adding a machine looks like in practice.
func TestNewNameJoinsAnExistingStateFile(t *testing.T) {
	m := newTestMonitor(t, "atsos")
	m.ping("atsos", start.Add(time.Minute), 0)
	m.save()

	later := start.Add(10 * time.Minute)
	grown, err := newMonitor([]string{"atsos", "nas"}, uniform(15*time.Minute, "atsos", "nas"), m.statePath, later, quiet())
	if err != nil {
		t.Fatalf("newMonitor: %v", err)
	}

	lines := grown.report(later)
	if len(lines) != 2 {
		t.Fatalf("report has %d lines, want 2", len(lines))
	}
	if !lines[0].LastSeen.Equal(start.Add(time.Minute)) {
		t.Errorf("atsos last seen = %s, want the stored value", lines[0].LastSeen)
	}
	if !lines[1].LastSeen.Equal(later) {
		t.Errorf("nas last seen = %s, want it armed at start-up", lines[1].LastSeen)
	}
}

func TestLoadRejectsACorruptStateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	// Starting fresh from an unreadable file would re-alert about outages
	// already reported, so it has to be refused loudly.
	if _, err := newMonitor([]string{"atsos"}, uniform(time.Minute, "atsos"), path, start, quiet()); err == nil {
		t.Fatal("newMonitor accepted a corrupt state file")
	}
}

func TestNewMonitorRequiresAtLeastOneName(t *testing.T) {
	if _, err := newMonitor(nil, uniform(time.Minute), filepath.Join(t.TempDir(), "s.json"), start, quiet()); err == nil {
		t.Fatal("newMonitor accepted an empty list")
	}
}

func TestSaveRoundTrip(t *testing.T) {
	m := newTestMonitor(t, "atsos")
	m.ping("atsos", start.Add(3*time.Minute), 0)
	m.save()

	reloaded, err := newMonitor([]string{"atsos"}, uniform(15*time.Minute, "atsos"), m.statePath, start.Add(time.Hour), quiet())
	if err != nil {
		t.Fatalf("newMonitor: %v", err)
	}
	if got := reloaded.report(start.Add(3 * time.Minute))[0]; !got.LastSeen.Equal(start.Add(3 * time.Minute)) {
		t.Errorf("last seen = %s, want the persisted value", got.LastSeen)
	}
}

// One process must serve clients that check in at different rates: a tunnel
// pinged every two minutes and a backup that runs hourly cannot share a grace
// period without one of them being wrong.
func TestEachMonitorHasItsOwnGrace(t *testing.T) {
	m, err := newMonitor([]string{"tunnel", "backup"},
		map[string]policy{"tunnel": {grace: 6 * time.Minute}, "backup": {grace: 3 * time.Hour}},
		filepath.Join(t.TempDir(), "state.json"), start, quiet())
	if err != nil {
		t.Fatalf("newMonitor: %v", err)
	}

	// Ten minutes of silence is an outage for the tunnel and nothing at all
	// for the backup.
	due := m.check(start.Add(10 * time.Minute))
	if len(due) != 1 || due[0].Name != "tunnel" {
		t.Fatalf("alerts = %+v, want only tunnel", due)
	}
	if due[0].Grace != 6*time.Minute {
		t.Errorf("alert reported grace %s, want the tunnel's own 6m", due[0].Grace)
	}

	// The backup is still inside its own window.
	if later := m.check(start.Add(time.Hour)); len(later) != 0 {
		t.Fatalf("alerts = %+v, want none: the backup tolerates three hours", later)
	}
	if later := m.check(start.Add(3*time.Hour + time.Minute)); len(later) != 1 || later[0].Name != "backup" {
		t.Fatalf("alerts = %+v, want the backup after its own grace", later)
	}
}

// The status page must judge each line by that monitor's own grace, or a
// healthy tunnel would be shown as silent next to a slow backup.
func TestReportUsesPerMonitorGrace(t *testing.T) {
	m, err := newMonitor([]string{"tunnel", "backup"},
		map[string]policy{"tunnel": {grace: 6 * time.Minute}, "backup": {grace: 3 * time.Hour}},
		filepath.Join(t.TempDir(), "state.json"), start, quiet())
	if err != nil {
		t.Fatalf("newMonitor: %v", err)
	}
	lines := m.report(start.Add(10 * time.Minute))
	if len(lines) != 2 {
		t.Fatalf("report has %d lines, want 2", len(lines))
	}
	byName := map[string]report{}
	for _, line := range lines {
		byName[line.Name] = line
	}
	if !byName["tunnel"].Silent {
		t.Error("tunnel is 10m quiet against a 6m grace and was not marked silent")
	}
	if byName["backup"].Silent {
		t.Error("backup is 10m quiet against a 3h grace and was marked silent")
	}
}

// A name with no entry must inherit rather than alert instantly: a config that
// predates per-client graces has to keep working.
func TestMonitorWithoutEntryInheritsTheLongestGrace(t *testing.T) {
	m, err := newMonitor([]string{"known", "unlisted"},
		map[string]policy{"known": {grace: 6 * time.Minute}, "unlisted": {}},
		filepath.Join(t.TempDir(), "state.json"), start, quiet())
	if err != nil {
		t.Fatalf("newMonitor: %v", err)
	}
	if due := m.check(start.Add(5 * time.Minute)); len(due) != 0 {
		t.Fatalf("alerts = %+v, want none: an unlisted name inherits, it does not alert at once", due)
	}
}

// A link that loses one beat and answers the next is not an outage. The
// multiplier buys that, and the status page admits the beat was missed instead
// of claiming everything is fine until the alert arrives.
func TestMissesTolerateABadLink(t *testing.T) {
	m, err := newMonitor([]string{"tunnel"}, withPolicy(2*time.Minute, 3, 1, "tunnel"),
		filepath.Join(t.TempDir(), "state.json"), start, quiet())
	if err != nil {
		t.Fatalf("newMonitor: %v", err)
	}

	// One grace of silence: a missed beat, not news.
	if due := m.check(start.Add(3 * time.Minute)); len(due) != 0 {
		t.Fatalf("alerted on the first miss: %+v", due)
	}
	if got := m.report(start.Add(3 * time.Minute))[0].State; got != "degraded" {
		t.Errorf("state = %q, want degraded: a beat was missed and nobody knows yet", got)
	}

	// Two: still quiet.
	if due := m.check(start.Add(5 * time.Minute)); len(due) != 0 {
		t.Fatalf("alerted on the second miss: %+v", due)
	}

	// Three graces is the limit the operator asked for.
	due := m.check(start.Add(6*time.Minute + time.Second))
	if len(due) != 1 {
		t.Fatalf("alerts = %+v, want one after three graces", due)
	}
	if due[0].Grace != 2*time.Minute || due[0].Misses != 3 {
		t.Errorf("alert says grace %s ×%d, want 2m ×3", due[0].Grace, due[0].Misses)
	}

	// And one outage is still one alert.
	if again := m.check(start.Add(20 * time.Minute)); len(again) != 0 {
		t.Fatalf("alerted twice for one outage: %+v", again)
	}
}

// One answered ping on a flapping link is luck. Recovery waits for the second,
// and the monitor is called recovering in between rather than ok.
func TestRecoveryWaitsForTheSecondBeat(t *testing.T) {
	m, err := newMonitor([]string{"tunnel"}, withPolicy(time.Minute, 1, 2, "tunnel"),
		filepath.Join(t.TempDir(), "state.json"), start, quiet())
	if err != nil {
		t.Fatalf("newMonitor: %v", err)
	}

	if due := m.check(start.Add(2 * time.Minute)); len(due) != 1 {
		t.Fatalf("expected an alert, got %+v", due)
	}
	if rec := m.ping("tunnel", start.Add(3*time.Minute), 0); rec != nil {
		t.Fatal("one beat was taken as proof the link is back")
	}
	if got := m.report(start.Add(3 * time.Minute))[0].State; got != "recovering" {
		t.Errorf("state = %q, want recovering", got)
	}
	if rec := m.ping("tunnel", start.Add(4*time.Minute), 0); rec == nil {
		t.Fatal("the second beat must end the outage")
	}
}

// Three outages in half an hour are one broken link, not three incidents: the
// pairs stop and a single summary says how bad it is.
func TestFlappingReplacesThePairs(t *testing.T) {
	m, err := newMonitor([]string{"tunnel"}, withPolicy(time.Minute, 1, 1, "tunnel"),
		filepath.Join(t.TempDir(), "state.json"), start, quiet())
	if err != nil {
		t.Fatalf("newMonitor: %v", err)
	}

	// Two whole outages first, reported the old way.
	for i := range 2 {
		down := start.Add(time.Duration(90+120*i) * time.Second)
		up := start.Add(time.Duration(120+120*i) * time.Second)
		if due := m.check(down); len(due) != 1 {
			t.Fatalf("outage %d: alerts = %+v, want one", i+1, due)
		}
		if rec := m.ping("tunnel", up, 0); rec == nil || rec.Flapping {
			t.Fatalf("outage %d: recovery = %+v, want a plain one", i+1, rec)
		}
	}

	// The third is where separate incidents stop being the honest reading.
	if due := m.check(start.Add(330 * time.Second)); len(due) != 1 {
		t.Fatalf("third outage: alerts = %+v, want one", due)
	}
	rec := m.ping("tunnel", start.Add(360*time.Second), 0)
	if rec == nil || !rec.Flapping {
		t.Fatalf("third recovery = %+v, want the flapping summary", rec)
	}
	if rec.Cycles != 3 {
		t.Errorf("summary counts %d outages, want 3", rec.Cycles)
	}
	if rec.Average != 2*time.Minute {
		t.Errorf("average silence = %s, want 2m", rec.Average)
	}

	// A fourth outage inside the window says nothing at all.
	if due := m.check(start.Add(450 * time.Second)); len(due) != 0 {
		t.Fatalf("a fourth outage inside the window alerted again: %+v", due)
	}
	if got := m.report(start.Add(450 * time.Second))[0].State; got != "silent" {
		t.Errorf("state = %q, want silent: it is still down", got)
	}
	if late := m.ping("tunnel", start.Add(480*time.Second), 0); late == nil || !late.Quiet {
		t.Fatalf("recovery inside a reported flap = %+v, want quiet", late)
	}

	// Past the window it is watched normally again.
	if due := m.check(start.Add(40 * time.Minute)); len(due) != 1 {
		t.Fatalf("after the window: alerts = %+v, want one", due)
	}
}

// A muted monitor keeps recording, because the day it is unmuted the history
// has to be there, but nothing about it is said.
func TestMutedMonitorSaysNothing(t *testing.T) {
	m, err := newMonitor([]string{"tunnel"}, withPolicy(time.Minute, 1, 1, "tunnel"),
		filepath.Join(t.TempDir(), "state.json"), start, quiet())
	if err != nil {
		t.Fatalf("newMonitor: %v", err)
	}
	if err := m.mute("tunnel", start.Add(time.Hour)); err != nil {
		t.Fatalf("mute: %v", err)
	}

	if due := m.check(start.Add(30 * time.Minute)); len(due) != 0 {
		t.Fatalf("a muted monitor alerted: %+v", due)
	}
	if got := m.report(start.Add(30 * time.Minute))[0].State; got != "muted" {
		t.Errorf("state = %q, want muted", got)
	}

	m.ping("tunnel", start.Add(40*time.Minute), 0)
	if got := m.report(start.Add(41 * time.Minute))[0]; !got.LastSeen.Equal(start.Add(40 * time.Minute)) {
		t.Errorf("a muted monitor stopped recording check-ins: %s", got.LastSeen)
	}

	// The mute expires on its own; nobody has to remember.
	if due := m.check(start.Add(2 * time.Hour)); len(due) != 1 {
		t.Fatalf("after the mute expired: alerts = %+v, want one", due)
	}
}

// The round trip a client reports is carried into the status page and into the
// alert, so "no heartbeat" and "eight seconds per packet" stay distinguishable.
func TestReportedRTTReachesTheAlert(t *testing.T) {
	m := newTestMonitor(t, "tunnel")
	m.ping("tunnel", start.Add(time.Minute), 8222*time.Millisecond)

	due := m.check(start.Add(30 * time.Minute))
	if len(due) != 1 {
		t.Fatalf("alerts = %+v, want one", due)
	}
	if due[0].RTT != 8222*time.Millisecond {
		t.Errorf("alert rtt = %s, want 8.222s", due[0].RTT)
	}
	if got := m.report(start.Add(30 * time.Minute))[0].RTT; got != 8222*time.Millisecond {
		t.Errorf("status rtt = %s, want 8.222s", got)
	}
}
