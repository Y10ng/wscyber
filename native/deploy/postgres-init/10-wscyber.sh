#!/bin/sh
# 试用 PostgreSQL 首次初始化：建非超级用户角色与库（pgschema 拒绝超级用户/BYPASSRLS 角色）。
# 仅 POSTGRES_PASSWORD 之外再读 WSCYBER_DB_PASSWORD；生产请改用外部数据库。
set -eu

DB_PASSWORD="${WSCYBER_DB_PASSWORD:-wscyber-trial}"

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname postgres <<EOSQL
CREATE ROLE wscyber LOGIN PASSWORD '${DB_PASSWORD}' NOSUPERUSER NOBYPASSRLS;
CREATE DATABASE wscyber OWNER wscyber;
EOSQL
