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

# Runtime: static binary on a minimal image, running as a non-root user.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/engine /engine
# WAL and snapshots live here; mount a volume to keep them across restarts.
VOLUME ["/data"]
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/engine", "-addr", ":8080", "-data", "/data"]
CMD ["-markets", "BTC-USD", "-sync", "fsync"]
