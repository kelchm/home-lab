# syntax=docker/dockerfile:1
# ebay-mcp behind Streamable HTTP. ../README.md covers updating.

FROM docker.io/library/node:26.15.1-bookworm-slim@sha256:91800df00693b328158b9ed5ed77eb28d63afdba500fed37789eed57dc17e214 AS build
WORKDIR /app
ARG PNPM_VERSION=11.28.2
RUN npm install --global --no-audit --no-fund --ignore-scripts "pnpm@${PNPM_VERSION}"
COPY package.json pnpm-lock.yaml ./
# Hoisted, so server.mjs can load the MCP SDK that ebay-mcp depends on.
RUN pnpm install --frozen-lockfile --prod --ignore-scripts --config.node-linker=hoisted

FROM docker.io/library/node:26.15.1-bookworm-slim@sha256:91800df00693b328158b9ed5ed77eb28d63afdba500fed37789eed57dc17e214
WORKDIR /app
COPY --from=build /app/node_modules ./node_modules
COPY package.json server.mjs ./
# The scope belongs to the image, so smoke.sh checks the tools the cluster gets.
ENV NODE_ENV=production EBAY_MCP_TOOLS=buy-browse EBAY_READ_ONLY=true
USER 1000:1000
EXPOSE 8000
CMD ["node", "server.mjs"]
