# den: a personal fx agent in a container.

FROM golang:1.27-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG DEN_VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=$DEN_VERSION" -o /out/den ./cmd/den

# transcribe-cli transcribes voice messages with the model DEN_VOICE_MODEL
# names. The commit is the one Hex pins: it carries Cohere Transcribe 2,
# which no release has yet. A local build tunes it for this machine's CPU;
# the published image sets TRANSCRIBE_NATIVE=OFF, so it runs on any CPU of
# its architecture, a little slower. One compiler per core: ggml's files take
# over 100 MB each, and an unbounded -j fills a small builder's memory.
FROM debian:trixie-slim AS transcribe
RUN apt-get update && apt-get install -y --no-install-recommends \
        build-essential ca-certificates cmake git && \
    rm -rf /var/lib/apt/lists/*
ARG TRANSCRIBE_COMMIT=48a100638f108a5c65ebce08658fb05a08cdf000
ARG TRANSCRIBE_NATIVE=ON
RUN git init -q /src && cd /src && \
    git fetch -q --depth 1 https://github.com/anomalyco/transcribe.cpp "$TRANSCRIBE_COMMIT" && \
    git checkout -q FETCH_HEAD && \
    cmake -S /src -B /src/build -DCMAKE_BUILD_TYPE=Release -DTRANSCRIBE_BUILD_TESTS=OFF \
        -DTRANSCRIBE_USE_SYSTEM_BLAS=OFF -DGGML_NATIVE="$TRANSCRIBE_NATIVE" && \
    cmake --build /src/build -j"$(nproc)" --target transcribe-cli && \
    strip /src/build/bin/transcribe-cli

# Lightpanda is a small headless browser the web skill uses for pages that
# need JavaScript.
FROM debian:trixie-slim AS downloads
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl && \
    rm -rf /var/lib/apt/lists/*
ARG LIGHTPANDA_VERSION=1.0.10
ARG LIGHTPANDA_SHA256_AARCH64=3e48324f29e8894e37794f32d6169b8f5a69bbbeda4744389f8511f0ce6c1260
ARG LIGHTPANDA_SHA256_X86_64=72b2d02b9deddbd168e9aef5ee57636fd016585413d26f6d5846d48944343e82
RUN arch=$(uname -m); \
    case "$arch" in \
        aarch64) sum=$LIGHTPANDA_SHA256_AARCH64 ;; \
        x86_64) sum=$LIGHTPANDA_SHA256_X86_64 ;; \
        *) echo "no Lightpanda release for $arch" >&2; exit 1 ;; \
    esac; \
    curl -fsSL -o /lightpanda \
        "https://github.com/lightpanda-io/browser/releases/download/$LIGHTPANDA_VERSION/lightpanda-$arch-linux" && \
    echo "$sum  /lightpanda" | sha256sum -c - && \
    chmod 755 /lightpanda

# fx is the agent. den needs a few changes fx does not have yet, so the
# image takes a release of the fork that carries them and checks its digest.
# The fork follows upstream fx's releases only, never the commits between
# them, so den runs fx code that upstream released.
# A Linux fx at build/fx, such as one built from an fx checkout, takes its
# place.
ARG FX_VERSION=v0.0.21-den.1
ARG FX_SHA256_AARCH64=c52ee94e7507f719c99d818b833d3747bbda3e9875d063251ea159a13db48824
ARG FX_SHA256_X86_64=92b692f0b2641128f35884c94e87cc9b68299a58e985185e2f486cd08b663373
COPY build/ /tmp/build/
RUN if [ -f /tmp/build/fx ]; then \
        cp /tmp/build/fx /fx; \
    else \
        arch=$(uname -m); \
        case "$arch" in \
            aarch64) sum=$FX_SHA256_AARCH64 ;; \
            x86_64) sum=$FX_SHA256_X86_64 ;; \
            *) echo "no fx release for $arch" >&2; exit 1 ;; \
        esac; \
        curl -fsSL -o /fx "https://github.com/unsady/fx/releases/download/$FX_VERSION/fx-linux-$arch" && \
        echo "$sum  /fx" | sha256sum -c -; \
    fi && \
    chmod 755 /fx

FROM debian:trixie-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
        bash ca-certificates curl git jq less opus-tools procps ripgrep sqlite3 tini tzdata xz-utils && \
    rm -rf /var/lib/apt/lists/*

# The agent installs its own tools, such as yt-dlp, in ~/.local/bin. Debian's
# /etc/profile resets PATH in the login shells fx runs commands in, and the
# home volume starts without a ~/.profile to add it back.
RUN printf '%s\n' 'case ":$PATH:" in *":$HOME/.local/bin:"*) ;; *) PATH="$HOME/.local/bin:$PATH" ;; esac' \
        > /etc/profile.d/local-bin.sh

# git reaches GitHub through den, which adds the user's token and asks before
# a push changes a branch the agent did not create.
RUN git config --system url."http://127.0.0.1:4300/".insteadOf https://github.com/ && \
    git config --system --add url."http://127.0.0.1:4300/".insteadOf git@github.com:

# claude, the Claude Pro/Max bridge, runs as its own user: the agent must not
# read the token in its environment, and it needs no root.
RUN useradd --create-home --uid 1000 --shell /bin/bash agent && \
    useradd --system --no-create-home --home-dir /var/lib/den/claude/config --shell /usr/sbin/nologin claude && \
    mkdir -p /var/lib/den /run/den

COPY --from=build /out/den /usr/local/bin/den
COPY --from=transcribe /src/build/bin/transcribe-cli /usr/local/bin/transcribe-cli
COPY --from=downloads /lightpanda /usr/local/bin/lightpanda
COPY --from=downloads /fx /usr/local/bin/fx
# Built-in skills belong to root, so the agent can read them but not change
# them. den links each into the agent's ~/.agents/skills on start, the
# profile skill folder where fx follows links into the folders that
# FX_SKILL_SYMLINK_AUTHORITIES names.
COPY skills /usr/share/den/skills

# fx reaches ChatGPT's Codex through den's model proxy, which holds the
# account's token; fx itself keeps only a stand-in.
ENV FX_TEST_OPENAI_CODEX_RESPONSES_URL=http://127.0.0.1:4100/codex/responses \
    FX_TEST_OPENAI_CODEX_MODELS_URL=http://127.0.0.1:4100/codex/models \
    FX_TEST_CHATGPT_TOKEN_URL=http://127.0.0.1:4100/codex-auth/oauth/token

# The same for a Grok subscription.
ENV FX_TEST_XAI_GROK_RESPONSES_URL=http://127.0.0.1:4100/grok/responses \
    FX_TEST_XAI_GROK_MODELS_URL=http://127.0.0.1:4100/grok/models \
    FX_TEST_XAI_GROK_MODALITIES_URL=http://127.0.0.1:4100/grok/language-models \
    FX_TEST_GROK_TOKEN_URL=http://127.0.0.1:4100/grok-auth/oauth2/token \
    FX_TEST_GROK_USERINFO_URL=http://127.0.0.1:4100/grok-auth/oauth2/userinfo \
    FX_TEST_GROK_REVOKE_URL=http://127.0.0.1:4100/grok-auth/oauth2/revoke

ENV DEN_STATE=/var/lib/den \
    DEN_SPACE=/home/agent/space \
    DEN_ARCHIVE=/home/agent/archive \
    DEN_INBOX=/home/agent/inbox \
    DEN_SKILLS=/usr/share/den/skills \
    DEN_FX_SKILLS=/home/agent/.agents/skills \
    FX_SKILL_SYMLINK_AUTHORITIES=/usr/share/den/skills \
    DEN_FX_SESSIONS=/home/agent/.fx/sessions/v2 \
    DEN_FX=/usr/local/bin/fx \
    DEN_SOCKET=/run/den/den.sock \
    DEN_AGENT_USER=agent \
    FX_SOUND=0

VOLUME ["/home/agent", "/var/lib/den"]

# The daemon runs as root to keep the secrets from the agent. It runs fx and
# `den init` as the agent user.
ENTRYPOINT ["tini", "--"]
CMD ["den", "serve"]
