#!/bin/sh
set -eu
umask 077

export MYSQL_PWD="$(cat /run/secrets/mysql_password)"
database=agents_anywhere

query() {
  mysql --protocol=TCP --host=mysql --user=agents --batch --skip-column-names "$database" "$@"
}

case "${1:-}" in
  backup)
    query --execute='SELECT version FROM schema_migrations ORDER BY version' > /snapshot/schema.txt
    test -s /snapshot/schema.txt
    mysqldump --protocol=TCP --host=mysql --user=agents \
      --single-transaction --skip-lock-tables --no-tablespaces --set-gtid-purged=OFF \
      --column-statistics=0 --hex-blob "$database" > /snapshot/mysql.sql
    tar -C /files -cf /snapshot/files.tar .
    if [ "$AA_BACKUP_UID" != 0 ]; then
      chown "$AA_BACKUP_UID:$AA_BACKUP_GID" /snapshot/schema.txt /snapshot/mysql.sql /snapshot/files.tar
    fi
    ;;
  restore)
    tables="$(query --execute='SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE()')"
    if [ "$tables" != 0 ] || [ -n "$(find /files -mindepth 1 -print -quit)" ]; then
      echo 'Restore target is not empty. Use a new Compose project.' >&2
      exit 1
    fi
    query < /snapshot/mysql.sql
    restored_schema="$(query --execute='SELECT version FROM schema_migrations ORDER BY version')"
    snapshot_schema="$(cat /snapshot/schema.txt)"
    if [ "$restored_schema" != "$snapshot_schema" ]; then
      echo 'Restored MySQL schema differs from the snapshot.' >&2
      exit 1
    fi
    tar --no-same-owner -xf /snapshot/files.tar -C /files
    chown -R 65532:65532 /files
    chmod 700 /files
    ;;
  *)
    echo 'Expected backup or restore' >&2
    exit 2
    ;;
esac
