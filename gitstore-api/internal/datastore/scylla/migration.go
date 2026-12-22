// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla/migrations"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/scylladb/gocqlx/v3"
	"github.com/scylladb/gocqlx/v3/migrate"
	"go.uber.org/zap"
)

const (
	lockKey             = "migration"
	lockTable           = "schema_migrations_lock"
	lockTTL             = 120 // seconds — self-expiry if holder crashes
	lockMaxRetries      = 3
	lockRetryBase       = 2 * time.Second
	schemaReadyTimeout  = 60 * time.Second
	schemaRetryBase     = 100 * time.Millisecond
	schemaRetryMaxDelay = 2 * time.Second
)

var migrationLibraryMu sync.Mutex

// Migrate prepares an existing keyspace without starting API listeners, CDC
// readers, or controllers. It uses the same fenced startup migration path.
func Migrate(ctx context.Context, cfg config.ScyllaConfig, log *zap.Logger) error {
	session, err := openSession(cfg)
	if err != nil {
		return err
	}
	defer session.Close()
	if err := RunMigrations(ctx, session, cfg.Keyspace, uuid.New().String(), log); err != nil {
		return err
	}
	return ValidateSchema(ctx, session)
}

// ValidateSchema is read-only. migrate.List/Pending cannot be used here because
// even listing through that library first executes CREATE TABLE IF NOT EXISTS.
func ValidateSchema(ctx context.Context, session *gocql.Session) error {
	files, err := fs.Glob(migrations.Files, "*.cql")
	if err != nil {
		return fmt.Errorf("scylla: read embedded migrations: %w", err)
	}
	if err := session.AwaitSchemaAgreement(ctx); err != nil {
		return fmt.Errorf("scylla: schema agreement: %w", err)
	}
	var history []migrate.Info
	query := fmt.Sprintf("SELECT name, checksum, done, start_time, end_time FROM gocqlx_migrate LIMIT %d", len(files)+1)
	if err := gocqlx.NewSession(session).ContextQuery(ctx, query, nil).SelectRelease(&history); err != nil {
		return fmt.Errorf("scylla: read migration history (prepare the keyspace with gitctl migrate before API startup): %w", err)
	}
	if err := validateMigrationHistory(history, migrations.Files); err != nil {
		return fmt.Errorf("scylla: incompatible schema: %w; prepare a compatible keyspace with the matching gitctl migrate", err)
	}
	return nil
}

func validateMigrationHistory(history []migrate.Info, bundle fs.FS) error {
	files, err := fs.Glob(bundle, "*.cql")
	if err != nil {
		return err
	}
	if len(files) == 0 || len(history) != len(files) {
		return fmt.Errorf("expected %d completed migrations, found %d", len(files), len(history))
	}
	sort.Strings(files)
	sort.Slice(history, func(i, j int) bool { return history[i].Name < history[j].Name })
	for i, name := range files {
		data, err := fs.ReadFile(bundle, name)
		if err != nil {
			return err
		}
		// Match gocqlx's ledger format, not a security/integrity signature.
		checksum := fmt.Sprintf("%x", md5.Sum(data))
		statements := strings.Count(string(data), ";")
		if strings.TrimSpace(string(data)[strings.LastIndex(string(data), ";")+1:]) != "" {
			statements++
		}
		applied := history[i]
		if applied.Name != name || applied.Checksum != checksum || applied.Done != statements || applied.EndTime.IsZero() {
			return fmt.Errorf("migration %s is missing, changed, or incomplete", name)
		}
	}
	return nil
}

// RunMigrations ensures the migration lock table exists, acquires a distributed
// LWT lock, applies all pending CQL migrations via gocqlx/migrate, then
// releases the lock. The session must already be scoped to the target keyspace.
//
// ScyllaDB schema changes are distributed metadata updates. The runner keeps
// migration authoring delegated to gocqlx/migrate, while enabling the library's
// per-statement schema-agreement wait for Scylla's distributed schema metadata.
// instanceID should be a unique string per process (e.g. a UUID).
func RunMigrations(ctx context.Context, rawSession *gocql.Session, keyspace, instanceID string, log *zap.Logger) error {
	return RunMigrationsWithFS(ctx, rawSession, keyspace, instanceID, log, migrations.Files)
}

// RunMigrationsWithFS runs the normal startup migration path with an explicit
// embedded migration bundle. Release tooling and tests use it to verify that a
// behavior rollback artifact retained every already-applied forward migration.
func RunMigrationsWithFS(
	ctx context.Context,
	rawSession *gocql.Session,
	keyspace, instanceID string,
	log *zap.Logger,
	migrationFiles fs.FS,
) error {
	if log == nil {
		log = zap.NewNop()
	}
	if migrationFiles == nil {
		return errors.New("migration files are required")
	}

	if err := preflightMigrationHistory(ctx, rawSession, keyspace, migrationFiles); err != nil {
		return fmt.Errorf("scylla: migration preflight failed before schema writes: %w", err)
	}

	if err := execSchemaStatement(ctx, rawSession, log,
		`CREATE TABLE IF NOT EXISTS schema_migrations_lock (
			lock_key    text PRIMARY KEY,
			holder      text,
			acquired_at timestamp
		)`,
	); err != nil {
		return fmt.Errorf("create lock table: %w", err)
	}
	if err := waitForTable(ctx, rawSession, keyspace, lockTable); err != nil {
		return fmt.Errorf("wait for lock table: %w", err)
	}

	log.Info("acquiring migration lock", zap.String("instance", instanceID))

	acquired, err := acquireLockWithRetry(ctx, rawSession, instanceID, log)
	if err != nil {
		return fmt.Errorf("migration lock: %w", err)
	}
	if !acquired {
		return errors.New("migration lock held by another instance after retries")
	}
	defer func() {
		if err := releaseLock(rawSession, instanceID); err != nil {
			log.Warn("failed to release migration lock", zap.Error(err))
		}
	}()

	session := gocqlx.NewSession(rawSession)

	log.Info("running CQL migrations")
	if err := recoverUnrecordedAddColumns(ctx, rawSession, keyspace, migrationFiles); err != nil {
		return fmt.Errorf("recover migration progress: %w", err)
	}
	if err := applyGocqlxMigrations(ctx, session, migrationFiles); err != nil {
		return fmt.Errorf("apply migrations: %w", err)
	}

	log.Info("migrations complete")
	return nil
}

// preflightMigrationHistory is read-only: an incompatible or untracked
// keyspace must be rejected before creating or acquiring the migration lock.
// Coordinated activation must exclude incompatible concurrent schema writers:
// their writes cannot be fenced by a read-only check.
func preflightMigrationHistory(ctx context.Context, session *gocql.Session, keyspace string, bundle fs.FS) error {
	if err := session.AwaitSchemaAgreement(ctx); err != nil {
		return err
	}
	files, err := fs.Glob(bundle, "*.cql")
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return errors.New("no migration files found")
	}
	readHistory := func() (bool, error) {
		var table string
		err := session.Query("SELECT table_name FROM system_schema.tables WHERE keyspace_name=? AND table_name=?",
			keyspace, "gocqlx_migrate").WithContext(ctx).Scan(&table)
		if errors.Is(err, gocql.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		var history []migrate.Info
		query := fmt.Sprintf("SELECT name, checksum, done, end_time FROM gocqlx_migrate LIMIT %d", len(files)+1)
		if err := gocqlx.NewSession(session).ContextQuery(ctx, query, nil).SelectRelease(&history); err != nil {
			return false, err
		}
		if _, err := migrationHistoryRemaining(history, bundle); err != nil {
			return false, fmt.Errorf("%w; this keyspace was not modified, select a fresh compatible keyspace and reseed it instead of rewriting its ledger", err)
		}
		return len(history) > 0, nil
	}
	if exists, err := readHistory(); err != nil || exists {
		return err
	}

	iter := session.Query("SELECT table_name FROM system_schema.tables WHERE keyspace_name=? LIMIT 3",
		keyspace).WithContext(ctx).Iter()
	var table string
	untracked := false
	for iter.Scan(&table) {
		if table != "gocqlx_migrate" && table != lockTable {
			untracked = true
		}
	}
	if err := iter.Close(); err != nil {
		return err
	}
	if untracked {
		// A compatible migrator may have recorded its first statement and
		// created schema between the history read and this metadata read.
		if exists, err := readHistory(); err != nil || exists {
			return err
		}
		return errors.New("keyspace contains tables without recorded migration history; this keyspace was not modified, select a fresh compatible keyspace and reseed it")
	}
	for _, kind := range []struct{ table, name string }{
		{"views", "view_name"},
		{"types", "type_name"},
		{"functions", "function_name"},
		{"aggregates", "aggregate_name"},
	} {
		query := fmt.Sprintf("SELECT %s FROM system_schema.%s WHERE keyspace_name=? LIMIT 1", kind.name, kind.table)
		err := session.Query(query, keyspace).WithContext(ctx).Scan(&table)
		if err == nil {
			if exists, err := readHistory(); err != nil || exists {
				return err
			}
			return fmt.Errorf("keyspace contains %s without recorded migration history; this keyspace was not modified, select a fresh compatible keyspace and reseed it", kind.table)
		}
		if !errors.Is(err, gocql.ErrNotFound) {
			return err
		}
	}
	return nil
}

var migrationAddColumn = regexp.MustCompile(`(?i)^ALTER\s+TABLE\s+([a-z][a-z0-9_]*)\s+ADD\s+([a-z][a-z0-9_]*)\s+([a-z][a-z0-9_]*)(?:\s+(STATIC))?$`)

func migrationAddColumnMatchesSchema(match []string, columnType, kind string) bool {
	expectedKind := "regular"
	if match[4] != "" {
		expectedKind = "static"
	}
	return columnType == strings.ToLower(match[3]) && kind == expectedKind
}

// ADD is not idempotent when DDL commits before its ledger update. Only an
// unfinished, unchanged migration and an exact existing column prove recovery.
func recoverUnrecordedAddColumns(ctx context.Context, session *gocql.Session, keyspace string, bundle fs.FS) error {
	if err := session.AwaitSchemaAgreement(ctx); err != nil {
		return err
	}
	var table string
	err := session.Query("SELECT table_name FROM system_schema.tables WHERE keyspace_name=? AND table_name=?",
		keyspace, "gocqlx_migrate").WithContext(ctx).Scan(&table)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	files, err := fs.Glob(bundle, "*.cql")
	if err != nil {
		return err
	}
	var history []migrate.Info
	query := fmt.Sprintf("SELECT name, checksum, done, end_time FROM gocqlx_migrate LIMIT %d", len(files)+1)
	if err := gocqlx.NewSession(session).ContextQuery(ctx, query, nil).SelectRelease(&history); err != nil {
		return err
	}
	remaining, err := migrationHistoryRemaining(history, bundle)
	if err != nil {
		return err
	}
	for _, entry := range history {
		statements := remaining[entry.Name]
		for entry.Done < len(statements) {
			match := migrationAddColumn.FindStringSubmatch(strings.TrimSpace(statements[entry.Done]))
			if match == nil {
				break
			}
			var columnType, kind string
			err := session.Query(`SELECT type, kind FROM system_schema.columns
				WHERE keyspace_name=? AND table_name=? AND column_name=?`,
				keyspace, strings.ToLower(match[1]), strings.ToLower(match[2])).WithContext(ctx).Scan(&columnType, &kind)
			if errors.Is(err, gocql.ErrNotFound) {
				break
			}
			if err != nil {
				return err
			}
			if !migrationAddColumnMatchesSchema(match, columnType, kind) {
				return fmt.Errorf("migration %s has incompatible existing column %s.%s", entry.Name, match[1], match[2])
			}
			query := `UPDATE gocqlx_migrate SET done=? WHERE name=?
				IF checksum=? AND done=? AND end_time=null`
			args := []interface{}{entry.Done + 1, entry.Name, entry.Checksum, entry.Done}
			if !entry.EndTime.IsZero() {
				query = `UPDATE gocqlx_migrate SET done=? WHERE name=?
					IF checksum=? AND done=? AND end_time=?`
				args = append(args, entry.EndTime)
			}
			applied, err := session.Query(query, args...).WithContext(ctx).MapScanCAS(make(map[string]interface{}))
			if err != nil {
				return err
			}
			if !applied {
				return fmt.Errorf("migration %s progress changed during recovery", entry.Name)
			}
			entry.Done++
		}
		if statements != nil && entry.Done == len(statements) && entry.EndTime.IsZero() {
			// The library skips a fully recorded file without completing its ledger.
			applied, err := session.Query(`UPDATE gocqlx_migrate SET end_time=? WHERE name=?
				IF checksum=? AND done=? AND end_time=null`,
				time.Now().UTC(), entry.Name, entry.Checksum, entry.Done).WithContext(ctx).MapScanCAS(make(map[string]interface{}))
			if err != nil {
				return err
			}
			if !applied {
				return fmt.Errorf("migration %s completion changed during recovery", entry.Name)
			}
		}
	}
	return nil
}

func migrationHistoryRemaining(history []migrate.Info, bundle fs.FS) (map[string][]string, error) {
	files, err := fs.Glob(bundle, "*.cql")
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, errors.New("no migration files found")
	}
	if len(history) > len(files) {
		return nil, errors.New("database is ahead")
	}
	sort.Slice(history, func(i, j int) bool { return history[i].Name < history[j].Name })
	remaining := make(map[string][]string)
	for index, entry := range history {
		if entry.Name != files[index] {
			return nil, fmt.Errorf("inconsistent migrations: expected %s, found %s", files[index], entry.Name)
		}
		content, err := fs.ReadFile(bundle, entry.Name)
		if err != nil {
			return nil, fmt.Errorf("database is ahead or migration %s is unavailable: %w", entry.Name, err)
		}
		if entry.Checksum != fmt.Sprintf("%x", md5.Sum(content)) {
			return nil, fmt.Errorf("migration %s checksum changed", entry.Name)
		}
		statements := strings.Split(string(content), ";")
		if strings.TrimSpace(statements[len(statements)-1]) == "" {
			statements = statements[:len(statements)-1]
		}
		if entry.Done < 0 || entry.Done > len(statements) {
			return nil, fmt.Errorf("migration %s has invalid progress", entry.Name)
		}
		if index < len(history)-1 && (entry.EndTime.IsZero() || entry.Done != len(statements)) {
			return nil, fmt.Errorf("migration %s is incomplete before a later migration", entry.Name)
		}
		// gocqlx writes end_time after each statement, including partial files.
		if entry.EndTime.IsZero() || entry.Done < len(statements) {
			remaining[entry.Name] = statements
		}
	}
	return remaining, nil
}

func applyGocqlxMigrations(ctx context.Context, session gocqlx.Session, migrationFiles fs.FS) error {
	migrationLibraryMu.Lock()
	defer migrationLibraryMu.Unlock()

	previousAwait := migrate.DefaultAwaitSchemaAgreement
	migrate.DefaultAwaitSchemaAgreement = migrate.AwaitSchemaAgreementBeforeEachStatement
	defer func() {
		migrate.DefaultAwaitSchemaAgreement = previousAwait
	}()

	return migrate.FromFS(ctx, session, migrationFiles)
}

func acquireLockWithRetry(ctx context.Context, session *gocql.Session, instanceID string, log *zap.Logger) (bool, error) {
	for attempt := range lockMaxRetries {
		applied, err := acquireLock(session, instanceID)
		if err != nil {
			return false, err
		}
		if applied {
			return true, nil
		}

		wait := lockRetryBase * time.Duration(1<<attempt)
		log.Debug("migration lock held, retrying",
			zap.Int("attempt", attempt+1),
			zap.Duration("wait", wait),
		)

		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(wait):
		}
	}
	return false, nil
}

func acquireLock(session *gocql.Session, instanceID string) (bool, error) {
	// MapScanCAS handles variable result shapes: on success (applied=true) the
	// map is empty; on conflict (applied=false) it holds the existing row columns.
	dest := make(map[string]any)
	applied, err := session.Query(
		fmt.Sprintf(
			`INSERT INTO schema_migrations_lock (lock_key, holder, acquired_at)
			 VALUES (?, ?, ?)
			 IF NOT EXISTS USING TTL %d`,
			lockTTL,
		),
		lockKey, instanceID, time.Now(),
	).MapScanCAS(dest)
	return applied, err
}

func releaseLock(session *gocql.Session, instanceID string) error {
	// MapScanCAS handles variable result shapes on conditional DELETE.
	dest := make(map[string]any)
	applied, err := session.Query(
		`DELETE FROM schema_migrations_lock WHERE lock_key = ? IF holder = ?`,
		lockKey, instanceID,
	).MapScanCAS(dest)
	if err != nil {
		return err
	}
	if !applied {
		return errors.New("lock not held by this instance")
	}
	return nil
}

func execSchemaStatement(ctx context.Context, session *gocql.Session, log *zap.Logger, stmt string, args ...any) error {
	retryCtx, cancel := context.WithTimeout(ctx, schemaReadyTimeout)
	defer cancel()

	if err := session.AwaitSchemaAgreement(retryCtx); err != nil {
		return fmt.Errorf("await schema agreement before statement: %w", err)
	}

	if err := execTransientStatement(retryCtx, session, log, stmt, args...); err != nil {
		return err
	}

	if err := session.AwaitSchemaAgreement(retryCtx); err != nil {
		return fmt.Errorf("await schema agreement after statement: %w", err)
	}
	return nil
}

func execTransientStatement(ctx context.Context, session *gocql.Session, log *zap.Logger, stmt string, args ...any) error {
	delay := schemaRetryBase
	var lastErr error

	for {
		err := session.Query(stmt, args...).WithContext(ctx).RetryPolicy(nil).Exec()
		if err == nil {
			return nil
		}
		lastErr = err

		if !isTransientSchemaError(err) {
			return err
		}

		log.Debug("transient schema visibility error, retrying statement",
			zap.Error(err),
			zap.Duration("delay", delay),
		)

		if awaitErr := session.AwaitSchemaAgreement(ctx); awaitErr != nil && ctx.Err() != nil {
			return awaitErr
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%w: last schema error: %v", ctx.Err(), lastErr)
		case <-timer.C:
		}

		delay *= 2
		if delay > schemaRetryMaxDelay {
			delay = schemaRetryMaxDelay
		}
	}
}

func waitForTable(ctx context.Context, session *gocql.Session, keyspace, table string) error {
	retryCtx, cancel := context.WithTimeout(ctx, schemaReadyTimeout)
	defer cancel()

	delay := schemaRetryBase
	for {
		if err := session.AwaitSchemaAgreement(retryCtx); err != nil && retryCtx.Err() != nil {
			return err
		}

		var tableName string
		err := session.Query(
			`SELECT table_name FROM system_schema.tables WHERE keyspace_name = ? AND table_name = ?`,
			keyspace,
			table,
		).WithContext(retryCtx).Scan(&tableName)
		if err == nil && tableName == table {
			return nil
		}
		if err != nil && !errors.Is(err, gocql.ErrNotFound) && !isTransientSchemaError(err) {
			return err
		}

		timer := time.NewTimer(delay)
		select {
		case <-retryCtx.Done():
			timer.Stop()
			return fmt.Errorf("timed out waiting for table %s.%s: %w", keyspace, table, retryCtx.Err())
		case <-timer.C:
		}

		delay *= 2
		if delay > schemaRetryMaxDelay {
			delay = schemaRetryMaxDelay
		}
	}
}

func isTransientSchemaError(err error) bool {
	var requestErr gocql.RequestError
	if errors.As(err, &requestErr) {
		switch requestErr.Code() {
		case gocql.ErrCodeInvalid, gocql.ErrCodeConfig, gocql.ErrCodeServer:
		default:
			return false
		}
		return isTransientSchemaMessage(requestErr.Message())
	}

	return isTransientSchemaMessage(err.Error())
}

func isTransientSchemaMessage(msg string) bool {
	msg = strings.ToLower(msg)
	return strings.Contains(msg, "unconfigured table") ||
		strings.Contains(msg, "unconfigured columnfamily") ||
		strings.Contains(msg, "unconfigured keyspace")
}
