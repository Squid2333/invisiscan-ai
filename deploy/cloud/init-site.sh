#!/usr/bin/env bash
set -euo pipefail

case "$INVISISCAN_SITE" in
	a|cloud) ;;
	*) echo "INVISISCAN_SITE 必须为 a 或 cloud" >&2; exit 1 ;;
esac

# 发布在新数据卷初始化时建立。订阅在两端都就绪后按站点顺序创建。
psql_admin=(psql -X --username="$POSTGRES_USER" --dbname="$POSTGRES_DB" --set=ON_ERROR_STOP=1)
"${psql_admin[@]}" --file=/migrations/0001_init.sql
if [[ "$INVISISCAN_SITE" == cloud ]]; then
	"${psql_admin[@]}" --file=/migrations/0002_seed.sql
fi
"${psql_admin[@]}" --file=/migrations/0003_contract_checks.sql
"${psql_admin[@]}" --file="/migrations/site/$INVISISCAN_SITE/10_id_sequences.sql"
"${psql_admin[@]}" --file="/migrations/site/$INVISISCAN_SITE/20_publication.sql"

IFS= read -r INVISISCAN_REPL_PASSWORD </run/invisiscan/repl-password
INVISISCAN_REPL_PASSWORD="$INVISISCAN_REPL_PASSWORD" "${psql_admin[@]}" <<'SQL'
\getenv repl_password INVISISCAN_REPL_PASSWORD
ALTER ROLE invisiscan_repl PASSWORD :'repl_password';
SQL
