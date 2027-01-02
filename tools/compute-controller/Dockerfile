# syntax=docker/dockerfile:1
# Static multi-arch build for compute-controller. Compiles on the runner's
# native platform for both linux/amd64 and linux/arm64 without QEMU emulation.

FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS build
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
RUN go vet ./... && go test -count=1 -race ./...
ARG VERSION=0.1.1-dev
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=linux GOARCH="${TARGETARCH}" go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/compute-controller ./cmd/compute-controller

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/compute-controller /compute-controller
USER nonroot:nonroot
ENTRYPOINT ["/compute-controller"]
