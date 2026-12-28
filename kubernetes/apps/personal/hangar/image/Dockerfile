# syntax=docker/dockerfile:1
# Hangar 1.4.2 with our changes, from the fork. README.md covers updating.

FROM docker.io/library/node:26.15.1-bookworm-slim@sha256:91800df00693b328158b9ed5ed77eb28d63afdba500fed37789eed57dc17e214 AS ui
# Tag lab-1.4.2-5. The commit ID is the pin: Git refuses content that does not match it.
ADD https://github.com/kelchm/hangar.git#6d1cd02e526dd1c986bd68d777e022db1d3b4841 /src
WORKDIR /src/ui
# Node 26 no longer bundles Corepack; match ui/package.json's packageManager pin.
ARG PNPM_VERSION=11.28.2
RUN npm install --global --no-audit --no-fund --ignore-scripts "pnpm@${PNPM_VERSION}" \
    && pnpm install --frozen-lockfile \
    && pnpm run build

FROM docker.io/library/golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS build
COPY --from=ui /src /src
WORKDIR /src
RUN go mod download
# Our changes' own tests; the PostgreSQL half needs a server and is skipped.
RUN go test ./internal/repo -run TestListSearchesCards && go test ./internal/api -run 'TestListAndSearchEndpoints|TestCollectionEndpoints|TestUploadCommitAndBrowseEndpoints' && go test ./internal/cli -run 'TestImportHashesFilesOfTheSharedBlobStore|TestSymlinks' && go test ./internal/datasets/pipeline -run 'AfterConvert|PartialMirror' && go test ./internal/hfapi -run 'TestResolveRedirect|TestNewAndSettings'
ARG VERSION=1.4.2-dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/hangar ./cmd/hangar

# Upstream's image, with only the binary replaced.
FROM ghcr.io/hangar-hub/hangar:1.4.2@sha256:111e657e897535deb45711f2b3b48263374fa7bc2f1e73b7d28c1749ca432c41
COPY --from=build /out/hangar /usr/bin/hangar
# The licence, upstream's notices, the licences those name, and what we changed.
COPY --from=build /src/LICENSE /src/NOTICE /src/MODIFICATIONS.md /usr/share/doc/hangar/
COPY --from=build /src/internal/ollama/third_party/ollama/LICENSE /usr/share/doc/hangar/licences/Ollama.txt
COPY --from=build /src/internal/auth/common_passwords_LICENSE.txt /usr/share/doc/hangar/licences/SecLists.txt
