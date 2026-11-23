package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/go-sql-driver/mysql"
)

func TestDatabasePasswordFileMatchesMySQLImage(t *testing.T) {
	t.Setenv("AA_DATABASE_DSN", "")
	t.Setenv("AA_DATABASE_DSN_FILE", "")
	t.Setenv("AA_MYSQL_ADDRESS", "mysql:3306")
	t.Setenv("AA_MYSQL_DATABASE", "agents_anywhere")
	t.Setenv("AA_MYSQL_USER", "agents")
	t.Setenv("AA_MYSQL_PASSWORD", "")

	for _, tc := range []struct {
		name, ending, password string
	}{
		{"LF", "\n", "test-password"},
		{"legacy CRLF", "\r\n", "test-password\r"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "mysql_password")
			if err := os.WriteFile(file, []byte("test-password"+tc.ending), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("AA_MYSQL_PASSWORD_FILE", file)
			dsn, err := databaseDSN()
			if err != nil {
				t.Fatal(err)
			}
			config, err := mysql.ParseDSN(dsn)
			if err != nil {
				t.Fatal(err)
			}
			if config.Passwd != tc.password {
				t.Fatal("DSN password does not match MySQL's secret-file parsing")
			}
		})
	}
}
