package main

import (
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"

	"github.com/YoungsGao/agents-anywhere-go/internal/server"
	"github.com/go-sql-driver/mysql"
)

func envSecret(name string) (string, error) {
	value, path := os.Getenv(name), os.Getenv(name+"_FILE")
	if path == "" {
		return value, nil
	}
	if value != "" {
		return "", errors.New("set " + name + " or " + name + "_FILE")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", errors.New("cannot read " + name + "_FILE")
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 32769))
	if err != nil || len(data) > 32768 {
		return "", errors.New("invalid " + name + "_FILE")
	}
	if name == "AA_MYSQL_PASSWORD" {
		// MySQL's image reads MYSQL_PASSWORD_FILE through POSIX command
		// substitution, which removes trailing LFs and keeps a preceding CR.
		// Existing volumes may have been initialized from a Windows CRLF file.
		return strings.TrimRight(string(data), "\n"), nil
	}
	return strings.TrimRight(string(data), "\r\n"), nil
}

func databaseDSN() (string, error) {
	dsn, err := envSecret("AA_DATABASE_DSN")
	if err != nil || dsn != "" {
		return dsn, err
	}
	password, err := envSecret("AA_MYSQL_PASSWORD")
	if err != nil {
		return "", err
	}
	host, database, user := os.Getenv("AA_MYSQL_ADDRESS"), os.Getenv("AA_MYSQL_DATABASE"), os.Getenv("AA_MYSQL_USER")
	if host == "" || database == "" || user == "" || password == "" {
		return "", errors.New("set AA_DATABASE_DSN or AA_MYSQL_ADDRESS, AA_MYSQL_DATABASE, AA_MYSQL_USER and AA_MYSQL_PASSWORD[_FILE]")
	}
	if _, _, err := net.SplitHostPort(host); err != nil {
		return "", errors.New("AA_MYSQL_ADDRESS must contain host and port")
	}
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd, cfg.Net, cfg.Addr, cfg.DBName = user, password, "tcp", host, database
	cfg.Params = map[string]string{"charset": "utf8mb4"}
	return cfg.FormatDSN(), nil
}

func serverEnvironment() (server.Config, error) {
	var config server.Config
	var err error
	config.Secret, err = envSecret("AA_SECRET")
	if err != nil {
		return config, err
	}
	config.SetupToken, err = envSecret("AA_SETUP_TOKEN")
	if err != nil {
		return config, err
	}
	config.RedisURL, err = envSecret("AA_REDIS_URL")
	if err != nil {
		return config, err
	}
	config.RabbitMQURL, err = envSecret("AA_RABBITMQ_URL")
	if err != nil {
		return config, err
	}
	if value := os.Getenv("AA_REGISTRATION_OPEN"); value != "" {
		config.RegistrationOpen, err = strconv.ParseBool(value)
		if err != nil {
			return config, errors.New("AA_REGISTRATION_OPEN must be true or false")
		}
	}
	config.PublicOrigin, config.FilesDir = os.Getenv("AA_PUBLIC_ORIGIN"), os.Getenv("AA_FILES_DIR")
	config.WebDir, config.TokensURL = os.Getenv("AA_WEB_DIR"), os.Getenv("AA_TOKENS_URL")
	config.AllowedOrigins = commaList(os.Getenv("AA_ALLOWED_ORIGINS"))
	config.TrustedProxies = commaList(os.Getenv("AA_TRUSTED_PROXIES"))
	return config, nil
}

func logLevel(value string) (slog.Level, error) {
	var level slog.Level
	if value == "" {
		return slog.LevelInfo, nil
	}
	if err := level.UnmarshalText([]byte(value)); err != nil {
		return level, errors.New("invalid AA_LOG_LEVEL")
	}
	return level, nil
}
