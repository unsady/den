// Package config resolves den's paths and settings from the environment.
//
// The daemon and the CLI read the same variables, so in a container they are
// set once in the image. Outside a container the defaults live under $HOME.
package config

import (
	"os"
	"path/filepath"
	"strconv"
	"time"
)

type Config struct {
	// State holds the daemon's own files: jobs, run logs, and the socket.
	State string
	// Secrets is a directory of one-value files, such as telegram_token.
	Secrets string
	// Space is the agent's workspace and a git repository.
	Space string
	// Archive receives sessions exported as markdown.
	Archive string
	// Backups is a folder of the host that receives den's snapshots, or
	// empty without one.
	Backups string
	// Inbox receives the photos and files the user sends in the chat.
	Inbox string
	// Skills holds den's built-in skills, which the agent cannot change.
	// Empty, there are none.
	Skills string
	// FXSkills is a folder of the profile's skills where fx follows links:
	// ~/.agents/skills. fx does not follow them in ~/.fx/skills. den links
	// each built-in skill there.
	FXSkills string
	// Sessions is fx's session store.
	Sessions string
	// FX is the fx binary the daemon runs for jobs.
	FX string
	// AgentUser is the account jobs run as when the daemon runs as root.
	AgentUser string
	Socket    string
	// TranscribeURL is a speech-to-text endpoint with OpenAI's transcription
	// API. Voice messages are not transcribed when it is empty.
	TranscribeURL string
	// TranscribeModel is the model the endpoint is asked for, if it needs one.
	TranscribeModel string
	// VoiceModel is the catalog's model den downloads to transcribe
	// locally, such as parakeet-v3. Unset, nothing is downloaded.
	VoiceModel string
	// VoiceLanguage is the spoken language, or auto to detect it.
	VoiceLanguage string
	// JobTimeout bounds one job run.
	JobTimeout time.Duration
	// TurnTimeout bounds one chat turn. It only catches a turn that never
	// ends: TurnIdle ends one that stalls.
	TurnTimeout time.Duration
	// TurnIdle ends a turn, a chat's or a job's, in which fx said nothing
	// for this long: no text, thought, step or step result.
	TurnIdle time.Duration
	// ClaudeProcesses is how many idle claude processes den keeps; zero
	// takes the default.
	ClaudeProcesses int
	// Jobs is how many jobs run at once; zero takes the default.
	Jobs int
}

func Load() Config {
	home, _ := os.UserHomeDir()
	state := env("DEN_STATE", filepath.Join(home, ".den"))

	c := Config{
		State:     state,
		Secrets:   env("DEN_SECRETS", filepath.Join(state, "secrets")),
		Space:     env("DEN_SPACE", filepath.Join(home, "space")),
		Archive:   env("DEN_ARCHIVE", filepath.Join(home, "archive")),
		Backups:   os.Getenv("DEN_BACKUPS"),
		Inbox:     env("DEN_INBOX", filepath.Join(home, "inbox")),
		Skills:    os.Getenv("DEN_SKILLS"),
		FXSkills:  env("DEN_FX_SKILLS", filepath.Join(home, ".agents", "skills")),
		Sessions:  env("DEN_FX_SESSIONS", filepath.Join(home, ".fx", "sessions", "v2")),
		FX:        env("DEN_FX", "fx"),
		AgentUser: os.Getenv("DEN_AGENT_USER"),
		Socket:    env("DEN_SOCKET", filepath.Join(state, "den.sock")),

		TranscribeURL:   os.Getenv("DEN_TRANSCRIBE_URL"),
		TranscribeModel: os.Getenv("DEN_TRANSCRIBE_MODEL"),
		VoiceModel:      os.Getenv("DEN_VOICE_MODEL"),
		VoiceLanguage:   env("DEN_VOICE_LANGUAGE", "auto"),

		JobTimeout:  30 * time.Minute,
		TurnTimeout: 4 * time.Hour,
		// Longer than fx's shell waits on a command before it answers (5
		// minutes) and than den waits for the user to allow a request (15
		// minutes), so neither looks like a stall.
		TurnIdle: 20 * time.Minute,
	}

	c.JobTimeout = duration("DEN_JOB_TIMEOUT", c.JobTimeout)
	c.TurnTimeout = duration("DEN_TURN_TIMEOUT", c.TurnTimeout)
	c.TurnIdle = duration("DEN_TURN_IDLE", c.TurnIdle)

	c.ClaudeProcesses = positive("DEN_CLAUDE_PROCESSES")
	c.Jobs = positive("DEN_JOBS")

	return c
}

// duration is the positive duration in the variable, or fallback.
func duration(key string, fallback time.Duration) time.Duration {
	if d, err := time.ParseDuration(os.Getenv(key)); err == nil && d > 0 {
		return d
	}
	return fallback
}

// positive is the positive integer in the variable, or 0.
func positive(key string) int {
	n, err := strconv.Atoi(os.Getenv(key))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
