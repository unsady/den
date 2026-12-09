# Voice messages

den transcribes the voice messages you send, so the agent reads what you said, and the apps show the transcript. In the apps, the microphone by Send, or Command-D on the Mac, records what you say and den puts the text in the input, for you to check before sending. Both need one of the two setups below.

## In the container

Pick a model for your language and the container's memory, and den restarts with it:

```sh
den config set DEN_VOICE_MODEL parakeet-v3 DEN_VOICE_LANGUAGE auto
```

den downloads the model once and starts `transcribe-cli` from [transcribe.cpp](https://github.com/anomalyco/transcribe.cpp) for each voice message, so the model takes memory only while it works. When you pick another model, den deletes the one it replaces.

| Model | Download | Languages | Peak memory | 17 s of speech, 2 cores |
|---|---|---|---|---|
| `gigaam-v3` | 274 MB | Russian | 0.3 GB | 1.7 s |
| `whisper-small` | 270 MB | almost any | 0.4 GB | 3.9 s |
| `cohere-transcribe-2-nano` | 528 MB | 14: en, fr, de, es, it, pt, nl, pl, el, ar, ja, zh, vi, ko | 0.6–0.8 GB | under 1 s for 8 s of English |
| `parakeet-v3` | 740 MB | 25 European, Russian and Ukrainian among them | 1.2–1.5 GB | 2.6 s |
| `parakeet-unified-en` | 731 MB | English | about as `parakeet-v3` | |
| `whisper-large-v3-turbo` | 886 MB | almost any | 1 GB | 16 s |

`gigaam-v3` writes English words in Cyrillic. `parakeet-v3` and `cohere-transcribe-2-nano` take more memory the longer the message. The container has no swap, so a model that needs more than the container's memory fails: `den config set memory 2G` gives it more.

`DEN_VOICE_LANGUAGE` is your language, such as `en`, or `auto`. The Whisper and Cohere models use it; the others know one language or detect it.

## Through a service

A service with OpenAI's transcription API works instead: for Groq, run `den config set DEN_TRANSCRIBE_URL https://api.groq.com/openai/v1/audio/transcriptions DEN_TRANSCRIBE_MODEL whisper-large-v3-turbo` and `den secret set transcribe_key`.
