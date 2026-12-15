package server

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"embed"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

//go:embed schema/*.sql
var migrations embed.FS

const schemaVersion = "008_retire_workflows.sql"

func SchemaVersion() string { return schemaVersion }

var ErrSchemaMismatch = errors.New("database schema is incompatible with this build; use the matching image and backup")

func OpenDatabase(ctx context.Context, dsn string) (*gorm.DB, error) {
	config, err := driver.ParseDSN(dsn)
	if err != nil || config.DBName == "" {
		return nil, errors.New("invalid MySQL DSN or missing database name")
	}
	config.ParseTime = true
	config.Loc = time.UTC
	config.MultiStatements = false
	config.Timeout = 5 * time.Second
	config.ReadTimeout = 10 * time.Second
	config.WriteTimeout = 10 * time.Second
	connector, err := driver.NewConnector(config)
	if err != nil {
		return nil, errors.New("invalid MySQL configuration")
	}
	pool := sql.OpenDB(connector)
	pool.SetMaxOpenConns(24)
	pool.SetMaxIdleConns(8)
	pool.SetConnMaxLifetime(4 * time.Minute)
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: pool, SkipInitializeWithVersion: true}), &gorm.Config{
		DisableAutomaticPing: true, Logger: logger.Default.LogMode(logger.Silent),
	})
	if err == nil {
		err = pool.PingContext(ctx)
	}
	if err == nil {
		err = migrate(ctx, pool)
	}
	if err != nil {
		pool.Close()
		return nil, err
	}
	return db, nil
}

func migrate(ctx context.Context, pool *sql.DB) error {
	// A MySQL advisory lock belongs to a connection, so all migration work
	// uses the same reserved connection.
	conn, err := pool.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var got sql.NullInt64
	err = conn.QueryRowContext(ctx,
		"SELECT GET_LOCK(CONCAT('aa:', LEFT(SHA2(DATABASE(), 256), 60)), 10)").Scan(&got)
	if err != nil || !got.Valid || got.Int64 != 1 {
		return errors.New("could not acquire schema migration lock")
	}
	defer func() {
		release, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, err := conn.ExecContext(release, "SELECT RELEASE_LOCK(CONCAT('aa:', LEFT(SHA2(DATABASE(), 256), 60)))"); err != nil {
			// Discard a physical connection if the lock could not be released.
			_ = conn.Raw(func(any) error { return sqldriver.ErrBadConn })
		}
	}()
	_, err = conn.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS schema_migrations (version VARCHAR(100) PRIMARY KEY)")
	if err != nil {
		return err
	}
	files, err := migrations.ReadDir("schema")
	if err != nil {
		return err
	}
	var names []string
	for _, file := range files {
		names = append(names, file.Name())
	}
	sort.Strings(names)
	applied, err := conn.QueryContext(ctx, "SELECT version FROM schema_migrations ORDER BY version")
	if err != nil {
		return err
	}
	index := 0
	for applied.Next() {
		var found string
		if err := applied.Scan(&found); err != nil {
			_ = applied.Close()
			return err
		}
		if index >= len(names) || found != names[index] {
			_ = applied.Close()
			return ErrSchemaMismatch
		}
		index++
	}
	if err := applied.Err(); err != nil {
		_ = applied.Close()
		return err
	}
	if err := applied.Close(); err != nil {
		return err
	}
	for _, name := range names[index:] {
		body, err := migrations.ReadFile("schema/" + name)
		if err != nil {
			return err
		}
		// MySQL DDL commits independently. Every migration statement can
		// safely run again if the process stops before the version insert.
		for _, statement := range strings.Split(string(body), ";") {
			statement = strings.TrimSpace(statement)
			if statement == "" {
				continue
			}
			if _, err := conn.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("migration %s: %w", name, err)
			}
		}
		if _, err := conn.ExecContext(ctx, "INSERT INTO schema_migrations (version) VALUES (?)", name); err != nil {
			return err
		}
	}
	return nil
}

func duplicate(err error) bool {
	var mysqlError *driver.MySQLError
	return errors.As(err, &mysqlError) && mysqlError.Number == 1062
}

func retryableDB(err error) bool {
	var mysqlError *driver.MySQLError
	return errors.Is(err, context.DeadlineExceeded) ||
		(errors.As(err, &mysqlError) && (mysqlError.Number == 1205 || mysqlError.Number == 1213))
}
