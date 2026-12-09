FROM golang:1.27-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/awsched ./cmd/awsched

# Standalone vendor binaries, pinned and checksum-verified. No Node or Bun.
FROM debian:bookworm-slim AS fetch
RUN apt-get update \
    && apt-get install -y --no-install-recommends curl ca-certificates \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /out

ARG CODEX_VERSION=0.166.0
ARG CODEX_SHA256=a0bf572d2f93f056c6712a6da348e96078dc84f3885fd7be67807ef389cb3978
RUN curl -fsSL -o codex.tar.gz "https://github.com/openai/codex/releases/download/rust-v${CODEX_VERSION}/codex-x86_64-unknown-linux-musl.tar.gz" \
    && echo "${CODEX_SHA256}  codex.tar.gz" | sha256sum -c - \
    && tar -xzf codex.tar.gz \
    && mv codex-x86_64-unknown-linux-musl codex \
    && rm codex.tar.gz

ARG CLAUDE_VERSION=2.1.317
ARG CLAUDE_SHA256=eb224419e344575faa4a1f39b290b649425a10cd5ee2ef1d003480cd9ae57eb0
RUN curl -fsSL -o claude "https://downloads.claude.ai/claude-code-releases/${CLAUDE_VERSION}/linux-x64/claude" \
    && echo "${CLAUDE_SHA256}  claude" | sha256sum -c - \
    && chmod +x claude

# The installer verifies the build service's sha256 itself.
ARG OMP_VERSION=18.18.6
RUN curl -fsSL https://omp.sh/install | PI_INSTALL_DIR=/out sh -s -- --binary --ref "v${OMP_VERSION}"

FROM debian:bookworm-slim
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates bubblewrap \
    && rm -rf /var/lib/apt/lists/* \
    && useradd -u 1000 -m -d /home/app -s /usr/sbin/nologin app \
    && install -d -o app -g app -m 700 /data
COPY --from=fetch /out/codex /out/claude /out/omp /usr/local/bin/
COPY --from=build /out/awsched /usr/local/bin/awsched

ENV DATA_DIR=/data \
    LISTEN=0.0.0.0:8080 \
    TZ=Asia/Jakarta
VOLUME /data
USER 1000:1000
EXPOSE 8080
ENTRYPOINT ["awsched"]
CMD ["serve"]
