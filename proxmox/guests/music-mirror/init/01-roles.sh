#!/usr/bin/env bash
set -euo pipefail

: "${MIRROR_LOADER_PASSWORD:?MIRROR_LOADER_PASSWORD must be set in /srv/music-mirror/.env}"
: "${RITORNEL_RO_PASSWORD:?RITORNEL_RO_PASSWORD must be set in /srv/music-mirror/.env}"

psql -v ON_ERROR_STOP=1 \
  --username "${POSTGRES_USER:-postgres}" \
  --dbname "${POSTGRES_DB:-music_mirror}" <<'SQL'
\getenv loader_pw MIRROR_LOADER_PASSWORD
\getenv ro_pw RITORNEL_RO_PASSWORD
CREATE ROLE mirror_loader LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD :'loader_pw';
CREATE ROLE ritornel_ro LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD :'ro_pw';
ALTER ROLE ritornel_ro SET default_transaction_read_only = on;

ALTER DATABASE music_mirror OWNER TO mirror_loader;
REVOKE ALL ON DATABASE music_mirror FROM PUBLIC;
GRANT CONNECT, CREATE ON DATABASE music_mirror TO mirror_loader;
GRANT CONNECT ON DATABASE music_mirror TO ritornel_ro;

REVOKE CREATE ON SCHEMA public FROM PUBLIC;
GRANT USAGE ON SCHEMA public TO ritornel_ro;
REVOKE EXECUTE ON FUNCTION lo_create(oid), lo_creat(integer), lo_from_bytea(oid, bytea) FROM PUBLIC;

CREATE EXTENSION IF NOT EXISTS pg_trgm;
CREATE EXTENSION IF NOT EXISTS unaccent;
CREATE EXTENSION IF NOT EXISTS btree_gin;

ALTER DEFAULT PRIVILEGES FOR ROLE mirror_loader
  GRANT USAGE ON SCHEMAS TO ritornel_ro;
ALTER DEFAULT PRIVILEGES FOR ROLE mirror_loader
  GRANT SELECT ON TABLES TO ritornel_ro;
ALTER DEFAULT PRIVILEGES FOR ROLE mirror_loader
  GRANT SELECT ON SEQUENCES TO ritornel_ro;
SQL
