# syntax=docker/dockerfile:1

# Builds on the machine's own architecture and cross-compiles for the target:
# no cgo, so no emulation.
FROM --platform=$BUILDPLATFORM golang:1.26 AS build

WORKDIR /src

# Dependencies change far less often than the code, so they get a layer of
# their own that survives an ordinary commit.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY *.go ./
COPY oauth ./oauth

ARG TARGETOS TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/reddit-mcp .

# Execution container: a static binary only needs CA certificates, which
# distroless/static has. Runs as nonroot (65532).
FROM gcr.io/distroless/static:nonroot

COPY --from=build /out/reddit-mcp /reddit-mcp

# Also set REDDIT_MCP_PUBLIC_URL, and mount a volume at /data that the process can write to.
ENV REDDIT_MCP_DATA_DIR=/data REDDIT_MCP_PUBLIC_ADDR=:8081 REDDIT_MCP_PRIVATE_ADDR=:8080
EXPOSE 8080 8081
ENTRYPOINT ["/reddit-mcp"]
