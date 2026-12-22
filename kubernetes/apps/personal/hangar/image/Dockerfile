# syntax=docker/dockerfile:1
# Hangar v1.4.2 with the patches beside this file. README.md covers updating.

FROM docker.io/library/node:24.19.0-bookworm-slim@sha256:a9f5f7c91a432850b2a8a7797adf5eadb6c733ceed61167806cee7ea7fbc29df AS ui
# The commit ID is the pin: Git refuses content that does not match it.
ADD https://github.com/hangar-hub/hangar.git#d5099bc73e53313a7860ccc7d62c6982abc7bd57 /src
WORKDIR /src/ui
RUN corepack enable && pnpm install --frozen-lockfile && pnpm run build

FROM docker.io/library/golang:1.27.3-bookworm@sha256:dc0963f32053e4bc451d24d87e3892d42d01021b61f093e98eb95c0352bb84b0 AS build
COPY --from=ui /src /src
WORKDIR /src
COPY patches /patches
RUN git apply --verbose /patches/*.patch
RUN go mod download
# The patches' own tests; the PostgreSQL half needs a server and is skipped.
RUN go test ./internal/repo -run TestListSearchesCards && go test ./internal/cli -run 'TestImportHashesFilesOfTheSharedBlobStore|TestSymlinks'
ARG VERSION=1.4.2-dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/hangar ./cmd/hangar

# Upstream's image, with only the binary replaced.
FROM ghcr.io/hangar-hub/hangar:1.4.2@sha256:111e657e897535deb45711f2b3b48263374fa7bc2f1e73b7d28c1749ca432c41
COPY --from=build /out/hangar /usr/bin/hangar
# Upstream's licence and notices, the third-party licences those name, and ours.
COPY --from=build /src/LICENSE /src/NOTICE /usr/share/doc/hangar/
COPY --from=build /src/internal/ollama/third_party/ollama/LICENSE /usr/share/doc/hangar/licences/Ollama.txt
COPY licences /usr/share/doc/hangar/licences/
COPY MODIFICATIONS.md patches /usr/share/doc/hangar/
