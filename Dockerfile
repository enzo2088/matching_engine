# syntax=docker/dockerfile:1

# Build stage runs on the build machine's own architecture and cross-compiles
# for the target, so a multi-platform build needs no CPU emulation.
FROM --platform=$BUILDPLATFORM golang:1.27 AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/engine ./cmd/engine
# The runtime image has no shell, so create the data directory here.
RUN mkdir -p /out/data

# Runtime: static binary on a minimal image, running as a non-root user.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/engine /engine
# WAL and snapshots live here; mount a volume to keep them across restarts.
# The directory must exist and belong to nonroot (uid 65532) before VOLUME:
# otherwise Docker creates it owned by root and the engine cannot write to it.
COPY --from=build --chown=65532:65532 /out/data /data
VOLUME ["/data"]
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/engine", "-addr", ":8080", "-data", "/data"]
CMD ["-markets", "BTC-USD", "-sync", "fsync"]
