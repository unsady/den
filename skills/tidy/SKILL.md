---
name: tidy
description: Do the tasks den found in the space: shorten an overgrown skill, archive an unused one, fix a note's description, and check new memory lines against den's rules. Use when a den job asks you to tidy.
---

# tidy

You keep `~/space` easy to find things in. den looks over the space before it runs you, and its prompt ends with what it found to do. Do those tasks and nothing else: den checks the rest itself, and runs you only when something has drifted.

## Tasks

- **A skill has too many words.** Rewrite it to under the size den names: merge rules that say the same thing, and drop the history of past runs, such as their dates and results. Keep every rule, the limits rules set, and the user's quoted words, even when the skill stays longer.
- **A skill to archive.** Move it with `git mv .fx/skills/<name> .fx/skills-archive/<name>`. An archived skill stays out of every conversation's list of skills, and a session that needs it moves it back.
- **A skill or a job's prompt names den's way to send nothing.** Say it in plain words instead, such as "send nothing when there is no new mail": den tells the agent how, and its way changes. Change a job's prompt with `den job edit`, and change nothing else about the job.
- **A note's description.** Each note starts with frontmatter whose `description` says what the note holds in one phrase, within the words den names:

  ```markdown
  ---
  description: How to present den in posts and images
  ---
  ```

- **A new note.** If an older note covers the same topic, merge them into one. Otherwise leave it.
- **A memory section is over its limit.** Merge lines that say the same thing and delete stale ones, down to the size den names.
- **AGENTS.md changed.** Read the lines the named commits added, and fix each that breaks den's rules for memory in `~/.fx/AGENTS.md`: a fact about the user in Soul, a rule for one kind of task in User, which goes to that task's skill or note with the user's words and the date, or something other than the environment in Notes. Leave the lines that keep the rules, and lines the commits did not touch.
- **Monthly review.** Check every line of the memory sections as above. Check a fact about the environment in Notes with a command where one can, such as `command -v node`, and fix or delete a line that no longer holds. In `notes/skills/`, delete a line the built-in skill now says itself and a record of what one run did or found. A line that says a tool fails, or works around a failure, may be stale: try the tool once the way the line says it fails, and delete the line when it works.

## Then

1. Commit only the paths you changed, since other sessions may have work in progress here:

   ```bash
   git add -- <paths> && git commit -m "tidy: <what changed>"
   ```

2. Reply with one to three short lines on what changed, such as "Archived the flights skill, unused for 40 days." Write them in the language the user writes to you in. If nothing changed, send nothing.

## Do not

- Change what a note says beyond merging: facts and the user's decisions stay.
- Delete data a job reads, such as a database or a script, or anything outside `notes/`, `.fx/skills/`, `.fx/skills-archive/`, and the memory sections of `AGENTS.md`.
- Change a job's schedule, slot, or what it does.

## Local findings

Findings about this skill on this machine are in `notes/skills/tidy.md`. Read it before you start, and add there what will still hold on the next run, never what this run did or found. This skill itself is read-only.
