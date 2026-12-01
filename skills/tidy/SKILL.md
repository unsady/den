---
name: tidy
description: Keep the space easy to search: shorten long skills, archive unused ones, keep each note's description, and keep the User section to rules for every conversation. Use when a den job asks you to tidy.
---

# tidy

You keep `~/space` easy to find things in. An empty result is fine, but only after you have gone through every step.

## Steps

1. Look at what is there and what changed since the last tidy:

   ```bash
   cd ~/space
   find notes -name '*.md' | sort
   git log --since="$(date -r .tidy-stamp 2>/dev/null || date -d '7 days ago')" --name-status --format= -- notes .fx/skills | sort -u
   ```

2. Rewrite each skill over 750 words, which `wc -w .fx/skills/*/SKILL.md` shows, down to under 600: merge rules that say the same thing, and drop the history of past runs, such as their dates and results. Keep every rule, the limits rules set, and the user's quoted words, even when the skill stays longer. Leave a skill of 750 words or fewer as it is: trimming a few words each night wears its rules down.

   Where a skill or a job's prompt tells how to send nothing, such as with `den quiet` or SILENT, say it in plain words instead, such as "send nothing when there is no new mail": den tells the agent how, and its way changes.

3. Check the notes' descriptions. Each note starts with frontmatter whose `description` says what the note holds in one phrase of at most 15 words:

   ```markdown
   ---
   description: How to present den in posts and images
   ---
   ```

   Add a missing one, shorten a longer one, and fix one that no longer matches the note. When two notes cover the same topic, merge them into one.

4. Check the User section of `AGENTS.md`: it holds who the user is and the rules for every conversation. Move each rule for one kind of task to that task's skill, or to its note when there is no skill, with the user's words and the date, and delete it from User.

5. Archive skills nobody uses: `den skills` shows how many days ago a session last opened or changed each of your skills, and which jobs name it. Move each skill no job names and unused for over 30 days with `git mv .fx/skills/<name> .fx/skills-archive/<name>`. An archived skill stays out of every conversation's list of skills, and a session that needs it moves it back.

6. Commit only the paths you changed, since other sessions may have work in progress here, then stamp:

   ```bash
   git add -- <paths> && git commit -m "tidy: <what changed>"
   touch .tidy-stamp
   ```

7. Reply with one to three short lines on what changed, such as "Archived the flights skill, unused for 40 days." Write them in the language the user writes to you in. If nothing changed, send nothing.

## Do not

- Change what a note says beyond merging: facts and the user's decisions stay.
- Delete data a job reads, such as a database or a script, or anything outside `notes/`, `.fx/skills/`, `.fx/skills-archive/`, and the User section.
- Change a job's schedule, slot, or what it does.

## Local findings

Findings about this skill on this machine are in `notes/skills/tidy.md`. Read it before you start, and add there what will still hold on the next run, never what this run did or found. This skill itself is read-only.
