package main

import (
	"fmt"
	"strings"
	"time"
)

// language is the language one conversation is held in. Telegram reports the
// client's locale on every message rather than on the chat, so changing the app
// language changes the next reply, not the whole history.
type language int

const (
	russian language = iota
	english
)

// languageFrom reads an IETF tag: "en", "en-US" and "EN" are English, a missing
// tag and everything else is Russian. Russian is the default because it is what
// this watchdog said before it knew any better, and a bot that suddenly starts
// answering in English to a client that sends no tag would be worse than one
// that answers in the wrong language once.
func languageFrom(code string) language {
	if strings.EqualFold(strings.SplitN(code, "-", 2)[0], "en") {
		return english
	}
	return russian
}

// words is one sentence in both languages. Keeping the two adjacent is what
// stops them drifting: a message added without a translation does not compile.
type words struct{ ru, en string }

func (l language) say(w words) string {
	if l == english {
		return w.en
	}
	return w.ru
}

func (l language) sayf(w words, args ...any) string {
	return fmt.Sprintf(l.say(w), args...)
}

var (
	wordsHelp = words{
		ru: "/status — когда каждый последний раз отзывался\n" +
			"/mute <имя> [1h] — не писать про него\n" +
			"/unmute <имя> — снова писать",
		en: "/status — when each one last checked in\n" +
			"/mute <name> [1h] — stay quiet about it\n" +
			"/unmute <name> — speak again",
	}
	wordsUnknownCommand = words{"неизвестная команда. ", "unknown command. "}

	// The markers after a status line, one per state that is not plain "ok".
	wordsSilent     = words{" — тишина", " — silent"}
	wordsRecovering = words{" — возвращается", " — recovering"}
	wordsFlapping   = words{" — дёргается", " — flapping"}
	wordsDegraded   = words{" — опаздывает", " — late"}
	wordsMuted      = words{" — замьючен", " — muted"}

	wordsMuteWho      = words{"кого? /mute <имя> [1h]", "which one? /mute <name> [1h]"}
	wordsUnmuteWho    = words{"кого? /unmute <имя>", "which one? /unmute <name>"}
	wordsBadDuration  = words{"не понял срок: %s, жду 30m или 2h", "not a duration: %s, try 30m or 2h"}
	wordsNoMonitor    = words{"нет такого монитора: %s", "no such monitor: %s"}
	wordsQuietUntil   = words{"%s молчит до %s", "%s is quiet until %s"}
	wordsWatchedAgain = words{
		"%s снова под наблюдением",
		"%s is watched again",
	}
)

// stateIcon is the first thing the eye lands on: a list of machines is read at
// the left edge, and a tick or a cross says more there than any word after it.
// The icons carry no language, so they are the same in both.
func stateIcon(state string) string {
	switch state {
	case "ok":
		return "✅"
	case "degraded":
		return "⏳"
	case "recovering":
		return "🔄"
	case "flapping":
		return "⚠️"
	case "silent":
		return "❌"
	case "muted":
		return "🔇"
	default:
		return "•"
	}
}

// stateMarker is what a status line says when the state is not plain "ok".
func stateMarker(state string, lang language) string {
	switch state {
	case "silent":
		return lang.say(wordsSilent)
	case "recovering":
		return lang.say(wordsRecovering)
	case "flapping":
		return lang.say(wordsFlapping)
	case "degraded":
		return lang.say(wordsDegraded)
	case "muted":
		return lang.say(wordsMuted)
	default:
		return ""
	}
}

// agoIn renders a gap in the largest unit that still says something useful.
// Minutes stop being informative after a day, and seconds after a minute.
func agoIn(d time.Duration, lang language) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		n := int(d.Seconds())
		if lang == english {
			return fmt.Sprintf("%d %s ago", n, englishPlural(n, "second"))
		}
		return fmt.Sprintf("%d %s назад", n, plural(n, "секунду", "секунды", "секунд"))
	case d < time.Hour:
		n := int(d.Minutes())
		if lang == english {
			return fmt.Sprintf("%d %s ago", n, englishPlural(n, "minute"))
		}
		return fmt.Sprintf("%d %s назад", n, plural(n, "минуту", "минуты", "минут"))
	case d < 24*time.Hour:
		n := int(d.Hours())
		if lang == english {
			return fmt.Sprintf("%d %s ago", n, englishPlural(n, "hour"))
		}
		return fmt.Sprintf("%d %s назад", n, plural(n, "час", "часа", "часов"))
	default:
		n := int(d.Hours() / 24)
		if lang == english {
			return fmt.Sprintf("%d %s ago", n, englishPlural(n, "day"))
		}
		return fmt.Sprintf("%d %s назад", n, plural(n, "день", "дня", "дней"))
	}
}

// englishPlural is the whole of English's grammar here: one of a thing, more
// than one of it.
func englishPlural(n int, one string) string {
	if n == 1 {
		return one
	}
	return one + "s"
}
