# Reference

`install.sh` puts `den` in `~/.local/bin`, checks its digest, and runs `den setup`. The setup gets den's image, starts the container, and asks for the Telegram bot and the model's account; for a provider it starts with a good model, which Enter keeps.

## Commands on your computer

| Command | What it does |
|---|---|
| `den setup` | Sets den up, or finishes a setup |
| `den update` | Updates the `den` command and its image from the latest release, and recreates the container; notes, sessions, and secrets stay |
| `den start`, `den stop`, `den restart` | The container |
| `den status`, `den logs [-f]` | The container and the secrets den has; den's log, the last 30 MB, kept across updates and left out of backups |
| `den config`, `set <name> <value>...`, `unset <name>` | Shows the settings, or changes some and restarts den: `memory`, `cpus`, `runtime`, or a variable of the environment, such as `DEN_VOICE_MODEL` |
| `den login <provider>` | Adds a model provider or changes its key |
| `den connect`, `den connect google`, `mail`, `codex`, `grok`, `claude`, `typesafe` | Gmail, Calendar, and Drive, a mailbox, a ChatGPT, Grok or Claude subscription, TypeSafe's Jev for `den map`; alone, a list to pick from |
| `den disconnect <name>` | Takes back what `den connect` connected |
| `den service add`, `ls`, `rm` | Your own APIs; `add` alone asks for each detail |
| `den db add [--ssh <user@host>] [--about <text>] <name>`, `host <name> <host[:port]>`, `check`, `rm`, `ls` | A Postgres database the agent reads; asks for the connection string. `host` gives it a new address: [Postgres](services.md#postgres) |
| `den secret set <name>`, `ls`, `rm` | Any other secret, such as `github_token`; asks for its value |
| `den backup setup`, `den backup`, `ls`, `restore <file>` | Encrypted backups of den's state to a folder and S3: [Backups](backup.md) |
| `den stats [--since 2h] [--json]` | How the model providers did |
| `den fx`, `den shell` | fx or a shell as the agent |

Any other command, such as `den job ls`, runs inside the container. `den sessions ls` lists the latest sessions, and `den sessions rm <id>` deletes one and makes the chat forget it; `den sessions archive <id>` hides one from the app's feed, as the app does with a session unused for 3 days, until a new message in it. The settings are in `~/.config/den/config.json`: the container's memory and CPUs (1G and 2 at first), its environment, the folder for the agent's files, the folder for backups (`backups`), and the tool that runs it (`runtime`: `container`, `docker`, or `podman`). `den config set` changes one and restarts den; after an edit by hand, `den restart` applies them. Docker and Podman start den again after the computer restarts; with Apple's `container`, run `den start`.

The agent's files live in that folder on your computer. den's state and secrets live in the volume `den`, which keeps file permissions and survives `den update`. A shared folder may not keep permissions inside the container, so never put secrets in it.

## Inside the container

```
/usr/local/bin/{den,fx,lightpanda,transcribe-cli}
/usr/share/den/skills/   built-in skills, read-only
/var/lib/den/            den's state: jobs, runs, chat, model calls   (volume)
  secrets/               root only
/var/backups/den/        backups, encrypted                           (your folder, once set up)
/run/den/den.sock        the socket the agent's den command talks to
/home/agent/             the agent's home                             (your folder)
  .fx/                   fx settings and sessions
  .agents/skills/        links to the built-in skills
  .local/bin/            tools the agent installs, such as yt-dlp
  space/                 the agent's workspace, a git repository
    AGENTS.md            memory: the user and the environment
    .fx/skills/          the skills the agent writes
    notes/               lasting results, one file per topic
  archive/               past sessions as markdown, kept current by den
    jobs/                job runs
  inbox/                 photos and files from the chat
```

Do not run git in the agent's home on your computer: [Security](security.md#the-agents-folder) says why.

## Environment

Set these with `den config set <name> <value>`, which keeps them in `env` in `~/.config/den/config.json`.

| Variable | Default |
|---|---|
| `TZ` | your computer's time zone |
| `DEN_VOICE_MODEL` | none: no local transcription; models are in [voice.md](voice.md) |
| `DEN_VOICE_LANGUAGE` | `auto` |
| `DEN_TRANSCRIBE_URL` | none: no transcription service |
| `DEN_TRANSCRIBE_MODEL` | none: the service picks |
| `DEN_JOB_TIMEOUT` | `30m`, for a job |
| `DEN_TURN_TIMEOUT` | `4h`, for a chat turn |
| `DEN_TURN_IDLE` | `20m`: a job or chat turn in which the agent does nothing this long ends |
| `DEN_JOBS` | `2`: how many jobs run at once; the rest wait |
| `DEN_CLAUDE_PROCESSES` | `2`: how many Claude processes (about 250 MB each) den keeps; it closes the least recently used idle one beyond that |
