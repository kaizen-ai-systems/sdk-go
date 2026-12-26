package kaizen

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	// Outside string literals and quoted names, verified MySQL SQL has no
	// comment, no other quote and no ||, && or ! except in !=.
	mysqlQuoted        = regexp.MustCompile("'[^']*'|`[A-Za-z0-9_]+`")
	mysqlForbiddenText = regexp.MustCompile("[\"#'`]|--|/\\*|\\|\\||&&|!(?:[^=]|$)")

	// These modes read valid SQL differently from the checker. ANSI_QUOTES and
	// NO_BACKSLASH_ESCAPES are harmless: checked SQL has neither character.
	mysqlForbiddenMode = regexp.MustCompile(`(?i)ORACLE|PIPES_AS_CONCAT|HIGH_NOT_PRECEDENCE`)

	mysqlVersion = regexp.MustCompile(`^(?:5\.5\.5-)?(\d{1,4})\.(\d{1,4})`)
	// Matched as text because the SDK does not depend on a MySQL driver.
	mysqlInTransaction = regexp.MustCompile(`\bError 1568\b`)
)

func mysqlBinaryType(typeName string) bool {
	switch strings.ToUpper(typeName) {
	case "BINARY", "VARBINARY", "TINYBLOB", "BLOB", "MEDIUMBLOB", "LONGBLOB", "BIT", "GEOMETRY", "VECTOR":
		return true
	}
	return false
}

// executeVerifiedMySQL calls read, which runs the checked SQL, inside a read-only
// transaction on a pinned, idle connection.
//
// Invariants:
//  1. SET TRANSACTION fails with 1568 inside a transaction, before anything
//     could commit or roll back the caller's work.
//  2. The SQL runs unchanged between START TRANSACTION READ ONLY and ROLLBACK.
//  3. The connection leaves with its own timeout restored, or closed. A read
//     that already closed it leaves nothing to restore.
func executeVerifiedMySQL(ctx context.Context, conn *sql.Conn, sqlText string, timeout time.Duration, read func() error) (err error) {
	invalid := func(message string) error { return &KaizenError{Message: message, Code: "INVALID_REQUEST"} }

	// Alone, because PostgreSQL also answers it.
	var version string
	if err := conn.QueryRowContext(ctx, "SELECT VERSION()").Scan(&version); err != nil {
		return err
	}
	mariadb := strings.Contains(strings.ToLower(version), "mariadb")
	major, minor := 0, 0
	if m := mysqlVersion.FindStringSubmatch(version); m != nil {
		major, _ = strconv.Atoi(m[1])
		minor, _ = strconv.Atoi(m[2])
	}
	if mariadb && (major < 10 || major == 10 && minor < 6) || !mariadb && major < 8 {
		return invalid("this reply requires MySQL 8.0 or MariaDB 10.6 or later")
	}

	// MariaDB counts seconds to the microsecond, MySQL whole milliseconds.
	name, decimals, limit := "max_execution_time", 0, float64(timeout.Milliseconds())
	if mariadb {
		name, decimals, limit = "max_statement_time", 6, timeout.Seconds()
	}
	var sqlMode, client, connection string
	var saved float64
	if err := conn.QueryRowContext(ctx, "SELECT @@session.sql_mode, @@character_set_client, @@character_set_connection, @@session."+name).Scan(&sqlMode, &client, &connection, &saved); err != nil {
		return err
	}
	if mode := mysqlForbiddenMode.FindString(sqlMode); mode != "" {
		return invalid("refusing a MySQL connection in sql_mode " + strings.ToUpper(mode))
	}
	utf8Charset := func(name string) bool { return strings.HasPrefix(strings.ToLower(name), "utf8") }
	if strings.IndexFunc(sqlText, func(r rune) bool { return r > 0x7f }) >= 0 && !(utf8Charset(client) && utf8Charset(connection)) {
		return invalid("non-ASCII SQL requires a utf8mb4 MySQL connection")
	}
	if !(saved >= 0 && saved < 1e10) {
		return invalid("cannot read " + name + " from the MySQL connection")
	}
	if saved > 0 && saved < limit {
		limit = saved
	}
	setTimeout := func(value float64) string {
		return fmt.Sprintf("SET SESSION %s = %.*f", name, decimals, value)
	}

	if _, err := conn.ExecContext(ctx, "SET TRANSACTION READ ONLY"); err != nil {
		if mysqlInTransaction.MatchString(err.Error()) {
			return invalid("connection must be idle before ExecuteVerified")
		}
		discardConn(conn)
		return err
	}
	defer func() {
		// Cleanup must also run after ctx ends.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		_, cleanupErr := conn.ExecContext(ctx, "ROLLBACK")
		if cleanupErr == nil {
			_, cleanupErr = conn.ExecContext(ctx, setTimeout(saved))
		}
		if cleanupErr != nil {
			discardConn(conn)
			if err == nil {
				err = cleanupErr
			}
		}
	}()
	if _, err := conn.ExecContext(ctx, "START TRANSACTION READ ONLY"); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, setTimeout(limit)); err != nil {
		return err
	}
	return read()
}
