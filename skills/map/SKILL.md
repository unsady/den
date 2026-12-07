---
name: map
description: Classify, score, or extract fields from many similar items, such as emails, news, reviews, or transactions, by asking a cheap model about each item in its own short request with den map. Use instead of reading the items yourself when there are more than about 20 and each can be judged on its own.
---

# map

Reading a hundred items in your own session is slow and costly: every step resends all of them, and judgment slips as the context fills. `den map` asks a cheap model about each item in a separate request with the same instructions, a few at a time, so a hundred items take minutes and cents.

Use it when each item can be judged from its own text. Keep the work yourself when an item needs browsing, several steps, or comparison with the others.

## 1. Write the items

One JSON value per line in `~/space/.data/`, with an `id` and only what the judgment needs: cut markup and fields that do not matter.

```bash
jq -c '.records[] | {id, product, rating, text: (.body | .[0:8000])}' reviews.json > .data/reviews.jsonl
```

## 2. Write the instructions

Say what an item is, the criteria, and the exact JSON to answer with, with a small set of allowed values for any verdict. Put the hard cases you already know as short examples. When a wrong answer is costly, ask for a short exact quote from the item as evidence, and let unclear items take a value such as `uncertain` instead of a guess.

```text
You read one customer review of a desk lamp and decide whether it reports a defect.
Answer {"verdict": "defect|unclear|none", "quote": "<exact words from the review that decide it>", "reason": "<one sentence>"}.
Say defect only when the review describes something broken or failing; complaints about price or taste are none.
```

## 3. Try a few, then run them all

```bash
head -5 .data/reviews.jsonl > .data/reviews-try.jsonl
den map -p @.data/reviews-prompt.md .data/reviews-try.jsonl
den map -p @.data/reviews-prompt.md .data/reviews.jsonl
```

- A run waits for the user to allow it, unless they allowed that model for good. Its answer says what to do next.
- When den tells you a run ended, reply with what it found: the user has not seen its output. When the user denies a run, tell them what you wanted to run instead of retrying.
- In a scheduled job, a run den does not ask about goes in your own shell and may take minutes: if your shell returns while it still runs, wait on it again, up to 300000 ms.
- Leave `--effort` at the model's default: thinking keeps a model from rejecting on the first similar phrase. Use `--effort none`, twice as fast but blind to subtle cases, only when the user wants speed over care.
- `--workers` sets how many items run at once: 4 by default, at most 8.

Read the trial answers and fix the instructions before the full run. den prints how many items got each value, the tokens, and the cost, and writes one line per item to `<items>.out.jsonl`, with the answer under `answer`:

```bash
jq -c 'select(.answer.verdict == "defect") | {id, reason: .answer.reason}' .data/reviews.out.jsonl
```

If a run stops, `--resume` asks only about the items without an answer. The model is fx's own unless the user names one: `--model opencode-go/claude-haiku-5-5`. A ChatGPT, Grok, or Claude subscription works when you name its model, such as `--model codex/gpt-6-luna`, `--model grok/grok-4.5`, or `--model claude/haiku`; take a small one, since every item spends the subscription. `den models <words>` finds a model, such as `den models haiku`.

## Decision models: typed questions

`den about` lists the decision models the user connected, if any. A decision model answers typed questions with the probability of each answer instead of following instructions; it writes no text, so it cannot extract a field or give a reason. Ask one with `den map --model <decision model> --questions @file` instead of `-p`, an object of questions by name:

```json
{
  "verdict": {"type": "choice", "instructions": "Does this review report a defect of the lamp?", "criteria": {"defect": "Something is broken or failing.", "none": "Price, taste, or praise."}},
  "safety": {"type": "noul", "instructions": "Does the review describe a fire, shock, or burn?"}
}
```

- `choice` picks one of its `criteria`, named with what each means; `noul` is the probability of yes, from 0 to 1; `score` rates on `criteria`, a list of levels from lowest to highest.
- Each item, the whole JSON line, is what the questions are about.
- The answer holds each question's answer: `.answer.verdict.choice`, `.answer.verdict.confidence`, `.answer.safety.noul`. Treat a low confidence as unclear instead of asking for an `unclear` choice.

## 4. Check before you trust it

Spot-check a few answers of each value against their items, and check any quotes are really in the item. Look at the items you would act on yourself.

## 5. A screening that repeats

When the same screening runs again and again, such as new reviews every day, keep it to one pass so it stays fast and its reply stays short:

- Keep the user's criteria in one prompt file, such as `notes/<task>/prompt.md`, and pass it with `-p @`.
- Run one model over the new items only, never the whole history again. Spot-check when you set it up, not on every run.
- Let a small script turn the answers into what the user gets and save what must be kept. The reply lists only the items that match, or says there are none.
- When an answer was wrong, fix the criteria in the prompt file. Do not add a second model, a critic, more verdicts, or a round of reading items yourself: each makes every run slower and every reply harder to read, and the user can ask to see the unclear items.
