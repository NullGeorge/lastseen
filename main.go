// Command lastseen is a dead-man switch. Things check in over HTTP on a
// schedule; when one stops, it says so in Telegram once, and says so again
// when it comes back.
//
// It exists because a machine cannot report its own death. Anything that
// watches itself is blind to the failure that matters most, and silence from
// a healthy system looks exactly like silence from a burnt one.
//
// Nothing is ever sent to the things being watched: the only inbound surface
// is one secret path per monitor.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/NullGeorge/lastseen/internal/telegram"
	"github.com/NullGeorge/lastseen/internal/version"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}

	var err error
	switch os.Args[1] {
	case "run":
		err = run(os.Args[2:])
	case "init":
		err = initConfig(os.Args[2:], os.Stdout)
	case "urls":
		err = showURLs(os.Args[2:], os.Stdout)
	case "add":
		err = addMonitor(os.Args[2:], os.Stdout)
	case "rm":
		err = removeMonitor(os.Args[2:], os.Stdout)
	case "mute":
		err = muteMonitor(os.Args[2:], os.Stdout)
	case "unmute":
		err = unmuteMonitor(os.Args[2:], os.Stdout)
	case "version":
		fmt.Println("lastseen " + version.String())
	default:
		usage()
		os.Exit(1)
	}
	if err != nil {
		log.Fatal(err)
	}
}

func usage() {
	fmt.Println("usage: lastseen <run|init|urls|add|rm|mute|unmute|version>")
	fmt.Println("  init   -monitors a,b [-clients t=6m] [-misses 2] [-beats 2]  generate a config and print the urls")
	fmt.Println("  urls                                                         print them again")
	fmt.Println("  add    [-grace 6m] [-misses 2] [-beats 2] <name>              watch one more thing")
	fmt.Println("  rm     <name>                                                stop watching one thing")
	fmt.Println("  mute   <name> [-for 24h]                                     send nothing about it for a while")
	fmt.Println("  unmute <name>                                                start sending again")
	fmt.Println("  run                                                          the daemon itself")
	fmt.Println("all commands take -config, default " + defaultConfigPath)
}

// initConfig writes the config once and refuses to touch an existing one:
// regenerating the secret would silently orphan every client already using it.
func initConfig(args []string, out *os.File) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	configPath := fs.String("config", defaultConfigPath, "where to write the config")
	monitors := fs.String("monitors", "", "comma separated names to watch")
	// clients is name=grace pairs. The grace has to be settable per name,
	// because things watched by one process check in at rates that differ by
	// an order of magnitude.
	clients := fs.String("clients", "", "comma separated name=grace, e.g. tunnel=6m,backup=3h")
	misses := fs.Int("misses", 1, "silences tolerated before an alert; 2 waits out one bad beat")
	beats := fs.Int("beats", 1, "check-ins that prove a monitor is back; 2 waits out one lucky ping")
	listen := fs.String("listen", ":9000", "address to listen on")
	advertise := fs.String("advertise", "", "base url clients should use; detected when empty")
	grace := fs.Duration("grace", 15*time.Minute, "silence tolerated before alerting")
	every := fs.Duration("check-interval", 30*time.Second, "how often silence is evaluated")
	state := fs.String("state", "/var/lib/lastseen/state.json", "where last-seen is persisted")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if _, err := os.Stat(*configPath); err == nil {
		return fmt.Errorf("%s already exists: delete it first if you really mean to replace the secret", *configPath)
	}
	names, err := parseMonitors(*monitors)
	if err != nil {
		return err
	}
	if *misses < 1 || *beats < 1 {
		return fmt.Errorf("-misses and -beats are counts, at least 1")
	}
	declared, err := parseClients(*clients, names)
	if err != nil {
		return err
	}
	declared = withTolerances(declared, names, *misses, *beats)

	base := *advertise
	private := false
	if base == "" {
		if base, private, err = guessAdvertise(*listen); err != nil {
			return err
		}
	}
	if err := validateAdvertise(base); err != nil {
		return err
	}

	secret, err := newSecret()
	if err != nil {
		return err
	}

	cfg := &Config{
		Listen: *listen, Advertise: base, Secret: secret,
		Grace: Duration(*grace), CheckInterval: Duration(*every),
		State: *state, Monitors: names, Clients: declared,
	}
	if err := cfg.save(*configPath); err != nil {
		return err
	}

	fmt.Fprintf(out, "wrote %s\n\n", *configPath)
	printURLs(out, cfg)
	if private && *advertise == "" {
		fmt.Fprintf(out, "\nthat address is private, so these urls only work from the same network.\n")
		fmt.Fprintf(out, "pass -advertise to publish something reachable from outside.\n")
	}
	return nil
}

func showURLs(args []string, out *os.File) error {
	fs := flag.NewFlagSet("urls", flag.ContinueOnError)
	configPath := fs.String("config", defaultConfigPath, "config to read")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	printURLs(out, cfg)
	return nil
}

func addMonitor(args []string, out *os.File) error {
	fs := flag.NewFlagSet("add", flag.ContinueOnError)
	configPath := fs.String("config", defaultConfigPath, "config to update")
	grace := fs.Duration("grace", 0, "silence tolerated from this one; the config-wide value otherwise")
	misses := fs.Int("misses", 1, "silences tolerated before an alert")
	beats := fs.Int("beats", 1, "check-ins that prove it is back")
	name, flags, err := splitName(args)
	if err != nil {
		return err
	}
	if err := fs.Parse(flags); err != nil {
		return err
	}
	if name == "" {
		return fmt.Errorf("usage: lastseen add [-grace 6m] [-misses 2] [-beats 2] <name>")
	}
	if *misses < 1 || *beats < 1 {
		return fmt.Errorf("-misses and -beats are counts, at least 1")
	}

	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	// Reuse the same rules the daemon applies, so a name accepted here cannot
	// turn out to be unroutable later.
	if _, err := parseMonitors(strings.Join(append(cfg.Monitors, name), ",")); err != nil {
		return err
	}

	cfg.Monitors = append(cfg.Monitors, name)
	if *grace > 0 || *misses > 1 || *beats > 1 {
		if cfg.Clients == nil {
			cfg.Clients = map[string]Client{}
		}
		client := cfg.Clients[name]
		if *grace > 0 {
			client.Grace = Duration(*grace)
		}
		if *misses > 1 {
			client.MissesBeforeAlert = *misses
		}
		if *beats > 1 {
			client.BeatsBeforeRecovery = *beats
		}
		cfg.Clients[name] = client
	}
	if err := cfg.save(*configPath); err != nil {
		return err
	}
	fmt.Fprintf(out, "added %s, restart lastseen to start watching it\n\n", name)
	printURLs(out, cfg)
	return nil
}

// graceSummary renders the graces actually in force. One number is printed as
// one number; a spread is printed as the spread it is, because an operator
// reading "15m" while one client alerts at 6m has been misled.
func graceSummary(cfg *Config) string {
	distinct := map[time.Duration]bool{}
	for _, name := range cfg.Monitors {
		distinct[cfg.graceFor(name)] = true
	}
	if len(distinct) <= 1 {
		return time.Duration(cfg.Grace).String()
	}
	parts := make([]string, 0, len(cfg.Monitors))
	for _, name := range cfg.Monitors {
		parts = append(parts, fmt.Sprintf("%s=%s", name, cfg.graceFor(name)))
	}
	return strings.Join(parts, " ")
}

// parseClients reads "name=grace" pairs.
func parseClients(raw string, declared []string) (map[string]Client, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	known := map[string]bool{}
	for _, name := range declared {
		known[name] = true
	}

	out := map[string]Client{}
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		name, spec, ok := strings.Cut(entry, "=")
		if !ok {
			return nil, fmt.Errorf("client %q is not name=grace", entry)
		}
		if !known[name] {
			return nil, fmt.Errorf("client %q is not in -monitors", name)
		}
		grace, err := time.ParseDuration(strings.TrimSpace(spec))
		if err != nil {
			return nil, fmt.Errorf("client %s: %q is not a duration: %w", name, spec, err)
		}
		if grace <= 0 {
			return nil, fmt.Errorf("client %s: grace must be positive", name)
		}
		out[name] = Client{Grace: Duration(grace)}
	}
	return out, nil
}

func printURLs(out *os.File, cfg *Config) {
	for _, line := range cfg.urls() {
		fmt.Fprintln(out, line)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	configPath := fs.String("config", defaultConfigPath, "config to read")
	listen := fs.String("listen", "", "override the configured listen address")
	statePath := fs.String("state", "", "override the configured state path")
	apiURL := fs.String("telegram-api", telegram.DefaultBaseURL, "Bot API base url; override only for testing")
	chatID := fs.Int64("telegram-chat-id", 0, "chat that receives alerts; CHAT_ID otherwise")
	// Off by default, and it has to stay that way. The Bot API hands updates
	// to one getUpdates caller per token: a second one makes both ends trade
	// 409 Conflict and lose commands at random. This daemon cannot tell
	// whether something else already owns the bot, so it never assumes it.
	commands := fs.Bool("commands", false, "answer /status in the chat; only one process per bot token may poll for commands")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	if *listen != "" {
		cfg.Listen = *listen
	}
	if *statePath != "" {
		cfg.State = *statePath
	}

	botToken := strings.TrimSpace(os.Getenv("BOT_TOKEN"))
	if botToken == "" {
		return fmt.Errorf("BOT_TOKEN is not set")
	}
	chat, err := resolveChat(*chatID)
	if err != nil {
		return err
	}

	logger := log.Default()
	watches, err := newMonitor(cfg.Monitors, cfg.policies(), cfg.State, time.Now().UTC(), logger)
	if err != nil {
		return err
	}

	api := telegram.New(botToken, *apiURL)
	notify := func(ctx context.Context, text string) error {
		return api.SendMessage(ctx, chat, text)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	server := &http.Server{
		Addr:              cfg.Listen,
		Handler:           newMux(ctx, cfg.Secret, watches, notify),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	go watchLoop(ctx, watches, notify, time.Duration(cfg.CheckInterval))
	if *commands {
		go commandLoop(ctx, api, watches, chat, logger)
	}

	log.Printf("lastseen %s", version.String())
	log.Printf("listening on %s, alerting after %s of silence from: %s, commands=%t",
		cfg.Listen, graceSummary(cfg), strings.Join(cfg.Monitors, ", "), *commands)
	if err := server.ListenAndServe(); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

// withTolerances gives every declared monitor the same hysteresis, creating
// the per-client entry only when it has something to say. One is the plain
// behaviour and leaves the config untouched, so the file never repeats a
// default back at its reader.
func withTolerances(clients map[string]Client, names []string, misses, beats int) map[string]Client {
	if misses <= 1 && beats <= 1 {
		return clients
	}
	if clients == nil {
		clients = map[string]Client{}
	}
	for _, name := range names {
		client := clients[name]
		if misses > 1 {
			client.MissesBeforeAlert = misses
		}
		if beats > 1 {
			client.BeatsBeforeRecovery = beats
		}
		clients[name] = client
	}
	return clients
}

// removeMonitor stops watching a name. The machine is gone; leaving it
// declared means an outage that nobody can fix, reported forever.
func removeMonitor(args []string, out *os.File) error {
	fs := flag.NewFlagSet("rm", flag.ContinueOnError)
	configPath := fs.String("config", defaultConfigPath, "config to update")
	name, flags, err := splitName(args)
	if err != nil {
		return err
	}
	if err := fs.Parse(flags); err != nil {
		return err
	}
	if name == "" {
		return fmt.Errorf("usage: lastseen rm <name>")
	}

	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	kept := make([]string, 0, len(cfg.Monitors))
	found := false
	for _, existing := range cfg.Monitors {
		if existing == name {
			found = true
			continue
		}
		kept = append(kept, existing)
	}
	if !found {
		return fmt.Errorf("%q is not a monitor", name)
	}
	// A watchdog with nothing to watch is not one, and the daemon refuses to
	// start without a name; refusing here says why at the command that did it.
	if len(kept) == 0 {
		return fmt.Errorf("%q is the last monitor: remove its line from %s by hand if you really mean to stop watching everything", name, *configPath)
	}

	cfg.Monitors = kept
	delete(cfg.Clients, name)
	if err := cfg.save(*configPath); err != nil {
		return err
	}
	fmt.Fprintf(out, "removed %s, restart lastseen to stop watching it\n", name)
	fmt.Fprintf(out, "its line in the state file stays and is ignored\n")
	return nil
}

// muteMonitor asks the running daemon to stop talking about one name: the
// answer to a reboot, a re-cabling, a maintenance window. The monitor keeps
// recording, the chat stays quiet, and nobody restarts anything to say so.
func muteMonitor(args []string, out *os.File) error {
	fs := flag.NewFlagSet("mute", flag.ContinueOnError)
	configPath := fs.String("config", defaultConfigPath, "config whose daemon is asked")
	quiet := fs.Duration("for", time.Hour, "how long to stay quiet")
	where := fs.String("url", "", "daemon base url; the config's advertise otherwise")
	name, flags, err := splitName(args)
	if err != nil {
		return err
	}
	if err := fs.Parse(flags); err != nil {
		return err
	}
	if name == "" {
		return fmt.Errorf("usage: lastseen mute [-for 1h] [-url http://host:9000] <name>")
	}
	if *quiet <= 0 {
		return fmt.Errorf("-for must be positive; unmute ends a mute instead")
	}

	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	if !declaredMonitor(cfg, name) {
		return fmt.Errorf("%q is not a monitor", name)
	}

	answer, err := callControl(*where, cfg, "mute", name, *quiet)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, answer)
	return nil
}

func unmuteMonitor(args []string, out *os.File) error {
	fs := flag.NewFlagSet("unmute", flag.ContinueOnError)
	configPath := fs.String("config", defaultConfigPath, "config whose daemon is asked")
	where := fs.String("url", "", "daemon base url; the config's advertise otherwise")
	name, flags, err := splitName(args)
	if err != nil {
		return err
	}
	if err := fs.Parse(flags); err != nil {
		return err
	}
	if name == "" {
		return fmt.Errorf("usage: lastseen unmute [-url http://host:9000] <name>")
	}

	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	answer, err := callControl(*where, cfg, "unmute", name, 0)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, answer)
	return nil
}

// callControl is one write sent to the daemon. A mute is the only thing a
// second process may change, and it changes it where the state lives.
func callControl(where string, cfg *Config, action, name string, quiet time.Duration) (string, error) {
	base := strings.TrimSuffix(strings.TrimSpace(where), "/")
	if base == "" {
		base = strings.TrimSuffix(cfg.Advertise, "/")
	}
	endpoint := base + "/" + action + "/" + cfg.Secret + "/" + name
	if quiet > 0 {
		endpoint += "?for=" + quiet.String()
	}

	client := &http.Client{Timeout: 10 * time.Second}
	response, err := client.Post(endpoint, "text/plain", nil)
	if err != nil {
		return "", fmt.Errorf("cannot reach the daemon at %s: %w", base, err)
	}
	defer response.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(response.Body, 512))
	text := strings.TrimSpace(string(body))
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s answered %d: %s", base, response.StatusCode, text)
	}
	return text, nil
}

// splitName pulls the one positional argument out of args wherever it sits.
// Go's flag package stops at the first non-flag, and "mute tunnel -for 1h" is
// how the command actually gets typed; every flag here takes a value, so a bare
// word is always the name and never a flag's argument.
func splitName(args []string) (string, []string, error) {
	var name string
	flags := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if strings.HasPrefix(arg, "-") {
			flags = append(flags, arg)
			if strings.Contains(arg, "=") {
				continue
			}
			if i+1 < len(args) {
				flags = append(flags, args[i+1])
				i++
			}
			continue
		}
		if name != "" {
			return "", nil, fmt.Errorf("unexpected %q: one name only", arg)
		}
		name = arg
	}
	return name, flags, nil
}

func declaredMonitor(cfg *Config, name string) bool {
	for _, existing := range cfg.Monitors {
		if existing == name {
			return true
		}
	}
	return false
}

// parseMonitors rejects names that would not survive being a URL segment.
// Catching that here beats a monitor that silently can never be pinged.
func parseMonitors(list string) ([]string, error) {
	var names []string
	seen := make(map[string]bool)

	for _, raw := range strings.Split(list, ",") {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if strings.ContainsAny(name, "/?#% ") {
			return nil, fmt.Errorf("monitor name %q cannot be part of a url", name)
		}
		if seen[name] {
			return nil, fmt.Errorf("monitor %q is declared twice", name)
		}
		seen[name] = true
		names = append(names, name)
	}

	if len(names) == 0 {
		return nil, fmt.Errorf("-monitors is required, for example -monitors atsos,nas")
	}
	return names, nil
}

func resolveChat(flagValue int64) (int64, error) {
	if flagValue != 0 {
		return flagValue, nil
	}
	raw := strings.TrimSpace(os.Getenv("CHAT_ID"))
	chat, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("CHAT_ID %q is not a chat id: %w", raw, err)
	}
	return chat, nil
}
