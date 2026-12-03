---
name: reflect
description: Review the conversations since the last review and update memory and skills from what the user corrected, taught, or asked to remember. Use when a den job asks you to reflect.
---

# reflect

You learn from past sessions here. An empty result is fine, but only after you have read every conversation in the digest.

## Steps

1. Get the conversations since the last review, or from the last day when there was none:

   ```bash
   den sessions recent --after .reflect-stamp
   ```

   It writes one digest to a file and names it: what the user wrote, with the replies and one line per tool call, the oldest session first. Runs of jobs the user did not answer are left out. A long backlog comes in parts of about 50k tokens: review this part only, and den runs you again for the next.

2. If the digest says there are no conversations, run the `touch` command it ends with, if any, and send nothing.

3. Read the whole digest file. A read returns at most 400 lines, so ask for all its parts at once, with offsets, in one turn. The user's messages carry most of the signal: corrections, "remember", "always", "don't", and frustration with how something was done. A file the user sent shows as its path, which you can open when the reply does not make it clear.

4. Decide what to change, using the rules below. Read a skill or section before you edit it.

5. Make the edits. Then check each line you added, and delete it when an answer is no:

   - A User line: can you quote the user's own words that say it?
   - Will it still be true and useful in a month?
   - Is it a method that worked, and not a setup failure, a tool that "does not work", or a story of one session?
   - Is it new, and not already in a built-in skill or another note?

6. Commit only the paths you changed, since other sessions may have work in progress here, then run the `touch` command the digest ends with, which marks where this part ends:

   ```bash
   git add -- <paths> && git commit -m "reflect: <what changed>"
   ```

7. Reply with one to three short lines on what changed, such as "User: prefers short answers. Skill trip-planning: check visa rules first." Write them in the language the user writes to you in, since the reply goes to them. If nothing changed, send nothing.

## Where a lesson goes

- The Soul section of `AGENTS.md`: who you are, such as your name, gender, voice, and manner. Save only what the user said or confirmed, and write it about you, never about the user.
- The User section of `AGENTS.md`: who the user is and what they want everywhere. Save only what the user said or confirmed. Never infer traits from tone, topic, or the tools used. A one-off request is not a preference unless the user marked it general. A rule for one kind of task goes in that task's skill instead, even when User already holds such rules. Never guess the user's gender: write "the user", or "he" or "she" once the user said which.
- The Notes section of `AGENTS.md`: facts about the environment that matter in every session.
- A skill in `.fx/skills/<name>/SKILL.md`: how to do a kind of task for this user, including the steps, the commands that work, the user's preferences for the result, and pitfalls.
- `notes/skills/<name>.md`: what a built-in skill, one in `~/.agents/skills`, lacks or gets wrong here. Built-in skills are read-only, and a skill of your own must never share a built-in's name.
- `notes/`: one file per topic with what you know, such as decisions, plans, and lists, kept current in place.

One fact goes to one place. Keep the memory sections within their limits by merging or deleting stale lines.

Sessions may have saved a skill or a finding already, so check before you add one. Delete a line in `notes/skills/` that the built-in skill now says itself.

## Writing a skill

- Name a skill for a kind of task, such as `trip-planning`, never for one incident or date.
- Prefer to extend an existing skill over creating a new one. The same lesson learned twice is one rule.
- Write steps in order with the concrete commands. Attach each pitfall to its step as a rule with a short reason.
- Fix a wrong sentence in place instead of adding a correction below it.
- Give the skill a `description` that says when to use it. It is all a future session sees before it opens the skill.
- A wrong result is fixed in the rule or step that caused it, not with a new step that checks the old one.
- Keep a skill under about 700 words: it is a recipe, not a log of past runs.

## Do not save

- Failures caused by setup, such as a missing program or credential. The user can fix those, so they are not rules.
- Claims that a tool does not work. They turn into refusals long after the cause is fixed.
- Errors that went away on retry.
- A story of what happened in one session.
- Attempts that never worked. Save a method only when it succeeded.
- What the user is busy with now, such as testing or building den. It is not who they are.

## Local findings

Findings about this skill on this machine are in `notes/skills/reflect.md`. Read it before you start, and add there what will still hold on the next run, never what this run did or found. This skill itself is read-only.
