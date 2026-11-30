package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// collector stands in for Telegram and records what would have been said.
type collector struct {
	sent []string
	fail error
}

func (c *collector) notify(_ context.Context, text string) error {
	c.sent = append(c.sent, text)
	return c.fail
}

func TestOnlyDeclaredNamesBehindTheSecretAreServed(t *testing.T) {
	watches := newTestMonitor(t, "atsos", "nas")
	said := &collector{}
	server := httptest.NewServer(newMux(context.Background(), "s3cret", watches, said.notify))
	defer server.Close()

	ok := []string{"/ping/s3cret/atsos", "/ping/s3cret/nas", "/status/s3cret"}
	for _, path := range ok {
		response, err := http.Get(server.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", path, response.StatusCode)
		}
	}

	// A wrong secret, an undeclared name and a missing segment must all be
	// indistinguishable from "there is nothing here".
	refused := []string{
		"/ping/s3cret/intruder", "/ping/wrong/atsos", "/ping/s3cret",
		"/ping", "/status", "/status/wrong", "/", "/ping/s3cret/atsos/extra",
	}
	for _, path := range refused {
		response, err := http.Get(server.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, response.StatusCode)
		}
	}
}

func TestPingRecordsTheCheckInAndPersistsIt(t *testing.T) {
	watches := newTestMonitor(t, "atsos")
	said := &collector{}
	server := httptest.NewServer(newMux(context.Background(), "s3cret", watches, said.notify))
	defer server.Close()

	before := watches.report(start)[0].LastSeen
	response, err := http.Get(server.URL + "/ping/s3cret/atsos")
	if err != nil {
		t.Fatalf("ping: %v", err)
	}
	defer response.Body.Close()

	if after := watches.report(start)[0].LastSeen; !after.After(before) {
		t.Error("the check-in was not recorded")
	}
	// A watchdog that forgets across a restart is a watchdog that re-alerts.
	reloaded, err := newMonitor([]string{"atsos"}, uniform(time.Minute, "atsos"), watches.statePath, start, quiet())
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.report(start)[0].LastSeen.Equal(before) {
		t.Error("the check-in never reached the state file")
	}
	if len(said.sent) != 0 {
		t.Errorf("a routine ping sent %v, want silence", said.sent)
	}
}

func TestRecoveryIsAnnouncedOnceOnTheNextPing(t *testing.T) {
	watches := newTestMonitor(t, "atsos")
	said := &collector{}
	server := httptest.NewServer(newMux(context.Background(), "s3cret", watches, said.notify))
	defer server.Close()

	watches.check(start.Add(20 * time.Minute)) // raise the alert

	for range 2 {
		response, err := http.Get(server.URL + "/ping/s3cret/atsos")
		if err != nil {
			t.Fatalf("ping: %v", err)
		}
		response.Body.Close()
	}

	if len(said.sent) != 1 {
		t.Fatalf("sent %v, want exactly one recovery message", said.sent)
	}
	if !strings.Contains(said.sent[0], "✅ atsos is back") {
		t.Errorf("message = %q", said.sent[0])
	}
}

// A failing Telegram must not cost the check-in: the ping is the fact, the
// message is only the announcement.
func TestAFailedRecoveryStillRecordsThePing(t *testing.T) {
	watches := newTestMonitor(t, "atsos")
	said := &collector{fail: context.DeadlineExceeded}
	server := httptest.NewServer(newMux(context.Background(), "s3cret", watches, said.notify))
	defer server.Close()

	watches.check(start.Add(20 * time.Minute))
	response, err := http.Get(server.URL + "/ping/s3cret/atsos")
	if err != nil {
		t.Fatalf("ping: %v", err)
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200 even though the message failed", response.StatusCode)
	}
	if due := watches.check(start.Add(21 * time.Minute)); len(due) != 0 {
		t.Error("the alert was not cleared by the ping")
	}
}

func TestSweepAnnouncesEachSilenceOnce(t *testing.T) {
	watches := newTestMonitor(t, "atsos", "nas")
	said := &collector{}
	watches.ping("atsos", start.Add(30*time.Minute), 0)

	sweep(context.Background(), watches, said.notify, start.Add(30*time.Minute))
	if len(said.sent) != 1 {
		t.Fatalf("sent %v, want one alert for nas only", said.sent)
	}
	if !strings.Contains(said.sent[0], "❌ nas is silent") || !strings.Contains(said.sent[0], "tolerated 15m0s") {
		t.Errorf("message = %q", said.sent[0])
	}

	sweep(context.Background(), watches, said.notify, start.Add(45*time.Minute))
	if len(said.sent) != 1 {
		t.Errorf("sent %v, want no repeat while the outage continues", said.sent)
	}
}

func TestStatusPageNamesWhoIsQuiet(t *testing.T) {
	watches := newTestMonitor(t, "atsos", "nas")
	watches.ping("atsos", start.Add(29*time.Minute), 0)

	page := statusPage(watches, start.Add(30*time.Minute))
	lines := strings.Split(strings.TrimSpace(page), "\n")
	if len(lines) != 2 {
		t.Fatalf("status has %d lines, want 2:\n%s", len(lines), page)
	}
	if !strings.HasPrefix(lines[0], "atsos") || !strings.Contains(lines[0], "ok") {
		t.Errorf("atsos line = %q", lines[0])
	}
	if !strings.HasPrefix(lines[1], "nas") || !strings.Contains(lines[1], "silent") {
		t.Errorf("nas line = %q", lines[1])
	}
	if !strings.Contains(lines[1], "30m0s ago") {
		t.Errorf("nas line does not say how long: %q", lines[1])
	}
}

func TestWatchLoopStopsWithTheContext(t *testing.T) {
	watches := newTestMonitor(t, "atsos")
	said := &collector{}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		watchLoop(ctx, watches, said.notify, time.Millisecond)
		close(done)
	}()

	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("watchLoop ignored the cancelled context")
	}
}

// The json form has to carry the same answer as the text one, or a dashboard
// built on it will disagree with the person reading the page.
func TestStatusJSONCarriesTheSameAnswer(t *testing.T) {
	watches := newTestMonitor(t, "atsos")
	watches.ping("atsos", start.Add(time.Minute), 12*time.Millisecond)

	raw := statusJSON(watches, start.Add(2*time.Minute))
	entries := []statusEntry{}
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		t.Fatalf("status json is not json: %v (%s)", err, raw)
	}
	if len(entries) != 1 || entries[0].Name != "atsos" || entries[0].State != "ok" {
		t.Fatalf("entries = %+v", entries)
	}
	if entries[0].RTT != "12ms" {
		t.Errorf("rtt = %q, want 12ms", entries[0].RTT)
	}
	if entries[0].SinceSeen != "1m0s" {
		t.Errorf("since_seen = %q, want 1m0s", entries[0].SinceSeen)
	}
}

// An outside watcher has to be able to ask whether the watchdog itself is up,
// and that question must not need the key that silences every alarm.
func TestHealthAnswersWithoutTheSecret(t *testing.T) {
	watches := newTestMonitor(t, "atsos")
	said := &collector{}
	server := httptest.NewServer(newMux(context.Background(), "s3cret", watches, said.notify))
	defer server.Close()

	response, err := http.Get(server.URL + "/-/health")
	if err != nil {
		t.Fatalf("get health: %v", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read health: %v", err)
	}
	if response.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != `{"ok":true}` {
		t.Errorf("health = %d %q, want 200 and ok", response.StatusCode, body)
	}

	// Everything else still needs the secret.
	missing, err := http.Get(server.URL + "/status/wrong")
	if err != nil {
		t.Fatalf("get status: %v", err)
	}
	defer missing.Body.Close()
	if missing.StatusCode != http.StatusNotFound {
		t.Errorf("a guessed status path answered %d, want 404", missing.StatusCode)
	}
}

// The mute endpoint is the only write on the surface besides a ping, and it is
// a POST on purpose: the URL carries the secret, and a prefetched GET must not
// be able to silence a monitor.
func TestMuteEndpointTakesPostOnly(t *testing.T) {
	watches := newTestMonitor(t, "atsos")
	said := &collector{}
	server := httptest.NewServer(newMux(context.Background(), "s3cret", watches, said.notify))
	defer server.Close()

	response, err := http.Get(server.URL + "/mute/s3cret/atsos?for=1h")
	if err != nil {
		t.Fatalf("get mute: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET mute answered %d, want 405", response.StatusCode)
	}
	if got := watches.report(time.Now().UTC())[0].State; got == "muted" {
		t.Error("a GET muted the monitor")
	}

	bad, err := http.Post(server.URL+"/mute/s3cret/atsos?for=soon", "text/plain", nil)
	if err != nil {
		t.Fatalf("post bad duration: %v", err)
	}
	bad.Body.Close()
	if bad.StatusCode != http.StatusBadRequest {
		t.Errorf("a nonsense duration answered %d, want 400", bad.StatusCode)
	}

	good, err := http.Post(server.URL+"/mute/s3cret/atsos?for=1h", "text/plain", nil)
	if err != nil {
		t.Fatalf("post mute: %v", err)
	}
	good.Body.Close()
	if good.StatusCode != http.StatusOK {
		t.Errorf("mute answered %d, want 200", good.StatusCode)
	}
	if got := watches.report(time.Now().UTC())[0].State; got != "muted" {
		t.Errorf("state = %q, want muted", got)
	}

	// An undeclared name is a 404 from the router, as everywhere else.
	missing, err := http.Post(server.URL+"/mute/s3cret/ghost?for=1h", "text/plain", nil)
	if err != nil {
		t.Fatalf("post unknown name: %v", err)
	}
	missing.Body.Close()
	if missing.StatusCode != http.StatusNotFound {
		t.Errorf("an unknown name answered %d, want 404", missing.StatusCode)
	}

	up, err := http.Post(server.URL+"/unmute/s3cret/atsos", "text/plain", nil)
	if err != nil {
		t.Fatalf("post unmute: %v", err)
	}
	up.Body.Close()
	if got := watches.report(time.Now().UTC())[0].State; got == "muted" {
		t.Error("unmute left the monitor muted")
	}
}

// A mute has to survive a restart: the state file is what the daemon reads
// back, so a mute that lives only in memory is a mute nobody meant.
func TestMuteSurvivesRestart(t *testing.T) {
	watches := newTestMonitor(t, "atsos")
	if err := watches.mute("atsos", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("mute: %v", err)
	}
	watches.save()

	reloaded, err := newMonitor([]string{"atsos"}, uniform(time.Minute, "atsos"),
		watches.statePath, time.Now().UTC(), quiet())
	if err != nil {
		t.Fatalf("newMonitor: %v", err)
	}
	if got := reloaded.report(time.Now().UTC())[0].State; got != "muted" {
		t.Errorf("state after restart = %q, want muted", got)
	}
}

// The pair "back, then silent again in eight minutes" is what a flapping link
// produces; replacing it with one summary is the point of the window.
func TestFlappingSummaryReplacesThePair(t *testing.T) {
	text := recoveryText("tunnel", &recovery{Flapping: true, Cycles: 4, Average: 130 * time.Second})
	for _, want := range []string{"tunnel is flapping", "4 outages", "average 2m10s", "suppressed"} {
		if !strings.Contains(text, want) {
			t.Errorf("summary = %q, want it to mention %q", text, want)
		}
	}
}

// An alert has to say what was allowed and how bad the path was; "no heartbeat"
// on its own sends the reader to the router to find out what lastseen knew.
func TestSilentAlertSaysWhatWasTolerated(t *testing.T) {
	watches, err := newMonitor([]string{"tunnel"}, withPolicy(2*time.Minute, 3, 1, "tunnel"),
		filepath.Join(t.TempDir(), "state.json"), start, quiet())
	if err != nil {
		t.Fatalf("newMonitor: %v", err)
	}
	watches.ping("tunnel", start.Add(time.Minute), 8222*time.Millisecond)

	said := &collector{}
	sweep(context.Background(), watches, said.notify, start.Add(10*time.Minute))
	if len(said.sent) != 1 {
		t.Fatalf("sent %v, want one alert", said.sent)
	}
	for _, want := range []string{"tunnel is silent", "tolerated 2m0s ×3", "round trip: 8.222s"} {
		if !strings.Contains(said.sent[0], want) {
			t.Errorf("alert = %q, want it to mention %q", said.sent[0], want)
		}
	}
}
