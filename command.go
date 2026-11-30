package main

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/NullGeorge/lastseen/internal/telegram"
)

// pollWindow is how long one getUpdates call may hang open.
const pollWindow = 25 * time.Second

// pollRetryDelay is the pause after a failed poll, a variable so tests do not
// have to sit through it.
var pollRetryDelay = 5 * time.Second

// commandAPI is the slice of the Bot API the command loop needs.
type commandAPI interface {
	GetUpdates(ctx context.Context, offset int64, wait time.Duration) ([]telegram.Update, error)
	SendMessage(ctx context.Context, chatID int64, text string) error
}

// moscow is the zone the answer is written in. Fixed rather than the host's
// local time: the watchdog may be moved to another continent, and the reading
// must not change when it is.
var moscow = time.FixedZone("MSK", 3*60*60)

// commandLoop answers the question a watchdog gets asked out loud: when did
// each thing last check in. Silence means everything is fine, which is exactly
// why it is impossible to tell working from dead without asking.
//
// Only the alert chat is served. Answers are mostly reads; the one write is
// "be quiet about this for a while", which is what a reboot or a re-cabling
// needs and what used to require editing a file on the server. An unknown chat
// gets no reply at all, so probing the bot teaches nothing about who owns it.
func commandLoop(ctx context.Context, api commandAPI, watches *monitor, chatID int64, logger *log.Logger) {
	if logger == nil {
		logger = log.Default()
	}
	var offset int64

	for ctx.Err() == nil {
		updates, err := api.GetUpdates(ctx, offset, pollWindow)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			logger.Printf("commands: %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(pollRetryDelay):
			}
			continue
		}

		for _, update := range updates {
			offset = update.UpdateID + 1
			if update.Message == nil || update.Message.Chat.ID != chatID {
				continue
			}
			reply, changed := answer(update.Message.Text, watches, time.Now().UTC())
			if changed {
				// The mute is the only thing a command can change, and it has
				// to survive a restart the same way an alert does.
				watches.save()
			}
			if reply == "" {
				continue
			}
			if err := api.SendMessage(ctx, chatID, reply); err != nil {
				logger.Printf("commands: reply: %v", err)
			}
		}
	}
}

const commandHelp = "/status — когда каждый последний раз отзывался\n" +
	"/mute <имя> [1h] — не писать про него\n" +
	"/unmute <имя> — снова писать"

// answer maps one message to a reply and reports whether it changed anything.
// An empty reply means keep quiet.
func answer(text string, watches *monitor, now time.Time) (string, bool) {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return "", false
	}
	command := strings.ToLower(fields[0])
	// Telegram appends @botname when several bots share a group.
	if at := strings.IndexByte(command, '@'); at >= 0 {
		command = command[:at]
	}

	switch command {
	case "/status":
		return statusText(watches.report(now), now), false
	case "/mute":
		return muteReply(fields[1:], watches, now)
	case "/unmute":
		return unmuteReply(fields[1:], watches)
	case "/help", "/start":
		return commandHelp, false
	default:
		return "неизвестная команда. " + commandHelp, false
	}
}

// muteReply silences one monitor from the chat. The duration defaults to an
// hour because the thought behind the command is "I am rebooting it, be quiet",
// never "be quiet until someone remembers".
func muteReply(args []string, watches *monitor, now time.Time) (string, bool) {
	if len(args) == 0 {
		return "кого? /mute <имя> [1h]", false
	}
	quiet := time.Hour
	if len(args) > 1 {
		parsed, err := time.ParseDuration(args[1])
		if err != nil || parsed <= 0 {
			return "не понял срок: " + args[1] + ", жду 30m или 2h", false
		}
		quiet = parsed
	}

	name := args[0]
	if !declaredHere(watches, name) {
		// The monitor knows this error in English, for whoever reads the code;
		// the chat is read by a person at night, in Russian.
		return "нет такого монитора: " + name, false
	}
	until := now.Add(quiet).Truncate(time.Second)
	if err := watches.mute(name, until); err != nil {
		return err.Error(), false
	}
	return fmt.Sprintf("%s молчит до %s", name, clock(until, now)), true
}

func unmuteReply(args []string, watches *monitor) (string, bool) {
	if len(args) == 0 {
		return "кого? /unmute <имя>", false
	}
	if !declaredHere(watches, args[0]) {
		return "нет такого монитора: " + args[0], false
	}
	if err := watches.unmute(args[0]); err != nil {
		return err.Error(), false
	}
	return args[0] + " снова под наблюдением", true
}

func declaredHere(watches *monitor, name string) bool {
	for _, existing := range watches.names() {
		if existing == name {
			return true
		}
	}
	return false
}

// statusText renders one line per monitor: how long ago it was last heard from
// and at what time, both as they would be said aloud.
func statusText(lines []report, now time.Time) string {
	var text strings.Builder
	for i, line := range lines {
		if i > 0 {
			text.WriteString("\n")
		}
		fmt.Fprintf(&text, "%s: %s (%s)", line.Name, ago(line.SinceSeen), clock(line.LastSeen, now))
		// A state beyond "ok" is not a number to compare but a finding: the
		// reader must not have to work out that silence means trouble.
		if marker := stateMarker(line.State); marker != "" {
			text.WriteString(marker)
			if line.RTT > 0 {
				fmt.Fprintf(&text, ", rtt %s", line.RTT.Round(time.Millisecond))
			}
		}
	}
	return text.String()
}

// stateMarker is what a line says when the state is not plain "ok".
func stateMarker(state string) string {
	switch state {
	case "silent":
		return " — тишина"
	case "recovering":
		return " — возвращается"
	case "flapping":
		return " — дёргается"
	case "degraded":
		return " — опаздывает"
	case "muted":
		return " — замьючен"
	default:
		return ""
	}
}

// clock prints the moment itself, to the second. The date is added only when
// it is not today, because "12:34:56" is unambiguous for today and misleading
// for last Tuesday.
//
// Seconds are not decoration: two things on the same schedule land in the same
// minute, and a reply that stops at the minute reads as one check-in when it
// was really two.
func clock(at, now time.Time) string {
	local := at.In(moscow)
	if today := now.In(moscow); local.YearDay() == today.YearDay() && local.Year() == today.Year() {
		return local.Format("15:04:05")
	}
	return local.Format("02.01 15:04:05")
}

// ago renders a gap in the largest unit that still says something useful.
// Minutes stop being informative after a day, and seconds after a minute.
func ago(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		n := int(d.Seconds())
		return fmt.Sprintf("%d %s назад", n, plural(n, "секунду", "секунды", "секунд"))
	case d < time.Hour:
		n := int(d.Minutes())
		return fmt.Sprintf("%d %s назад", n, plural(n, "минуту", "минуты", "минут"))
	case d < 24*time.Hour:
		n := int(d.Hours())
		return fmt.Sprintf("%d %s назад", n, plural(n, "час", "часа", "часов"))
	default:
		n := int(d.Hours() / 24)
		return fmt.Sprintf("%d %s назад", n, plural(n, "день", "дня", "дней"))
	}
}

// plural picks the Russian form for n: 1 минуту, 2 минуты, 5 минут. The teens
// are the exception that catches naive implementations out — 11 takes the same
// form as 5, not the one 1 takes. n is a count, never negative: ago clamps a
// clock that went backwards before it gets here.
func plural(n int, one, few, many string) string {
	if mod100 := n % 100; mod100 >= 11 && mod100 <= 14 {
		return many
	}
	switch n % 10 {
	case 1:
		return one
	case 2, 3, 4:
		return few
	default:
		return many
	}
}
