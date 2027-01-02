# syntax=docker/dockerfile:1
# Static multi-arch build for spark-memguard. Compiles on the runner's native
# platform for both linux/amd64 and linux/arm64 without QEMU emulation.

FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS build
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
RUN go vet ./... && go test -race ./...
ARG VERSION=0.1.0-dev
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=linux GOARCH="${TARGETARCH}" go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/spark-memguard ./cmd/spark-memguard

FROM scratch
COPY --from=build /out/spark-memguard /spark-memguard
ENTRYPOINT ["/spark-memguard"]
