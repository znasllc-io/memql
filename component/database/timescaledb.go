package database

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/migrate"
	"github.com/znasllc-io/memql/core/common"
	"github.com/znasllc-io/memql/core/logger"
)

type TimescaleDBDatabase struct {
	*PostgresDatabase
}

const (
	memoryNodesTableName       = "MemoryNodes"
	secretMemoryNodesTableName = "SecretMemoryNodes"
)

var (
	//go:embed memory-nodes/migrations/*.sql
	timescaleMigrationsFS embed.FS
)

func NewTimescaleDBDatabase(componentName common.ComponentName, args ...DatabaseArg) (*TimescaleDBDatabase, error) {
	logger := logger.New(componentName, os.Stdout, slog.LevelInfo)
	options := append([]DatabaseArg{withTimescaleMigrations(logger)}, slices.Clone(args)...)
	db, err := NewPostgresDatabase(componentName, options...)

	if err != nil {
		return nil, err
	}

	return &TimescaleDBDatabase{PostgresDatabase: db}, nil
}

func withTimescaleMigrations(logger *slog.Logger) DatabaseArg {
	return OptionalCtorArg("timescaledb_migrations", func(cfg *config) {
		if cfg.migrations == nil {
			cfg.migrations = migrate.NewMigrations()
		}

		registerTimescaleMigrations(cfg.migrations, logger)
		cfg.initHooks = append(cfg.initHooks, timescaleExtensionInitHook(logger))
		cfg.postMigrationHooks = append(cfg.postMigrationHooks, timescaleExtensionPostHook(logger))
	})
}

func registerTimescaleMigrations(m *migrate.Migrations, logger *slog.Logger) {
	if m == nil {
		return
	}

	if err := m.Discover(timescaleMigrationsFS); err != nil {
		if logger != nil {
			logger.Error("failed to discover timescale migrations", "error", err)
		}
		panic(err)
	}

	// The Go migrations in the set, versioned and ordered exactly like the
	// .sql files above. Go because each does something SQL cannot here: the
	// restamp logs what it could not repair, and pgdriver discards a SQL
	// NOTICE (memql#5292); the concept-index pair inspects the catalog before
	// it trusts an index it did not see built, and builds per chunk only on a
	// hypertable (memql#5252); the readiness collapse deletes in bounded,
	// committed batches, which a .sql file can only write as one statement
	// (memql#5604).
	//
	// The recipient email digest is NOT among them (memql#6022): it adds a field
	// the previous release's replicas cannot write, so it is filled in by a sweep
	// the campaigns worker runs after a rollout (recipient_email_digest.go), never
	// by a migration that would run before one.
	registerSiteOwnerRestamp(m, logger)
	registerMemoryNodesConceptIndex(m, logger)
	registerMemoryNodesConceptIndexVerified(m, logger)
	registerModuleReadinessHistoryCollapse(m, logger)
	registerWorkRecoveryIndex(m, logger)
	registerRetentionIndexes(m, logger)
	registerSecretRetentionIndex(m, logger)
	registerWorkJournalLookupIndex(m, logger)
	registerEmailDigestLookupIndexes(m, logger)
	registerEmailProviderLookupIndex(m, logger)
	registerWorkRunOwnerLookupIndex(m, logger)
	registerWorkRunGoalLookupIndex(m, logger)
	registerWorkRunOwnerWalkIndex(m, logger)
	registerWorkRunSignatureLookupIndex(m, logger)
	registerAuthSessionHashLookupIndex(m, logger)
	registerWorkRunRevisionLookupIndex(m, logger)
	registerSiteAccessLookupIndexes(m, logger)
	registerInboundFailedLookupIndex(m, logger)
	registerAccountIndex(m, logger)
	registerCallsLookupIndexes(m, logger)
	registerCallsServerLookupIndex(m, logger)
	registerCallsOpenRoomLookupIndex(m, logger)
	registerCallsCredentialLookupIndexes(m, logger)
	registerCallsHistoryLookupIndex(m, logger)
	registerCallsSimulationLookupIndexes(m, logger)
	registerLibraryLookupIndexes(m, logger)
}

func timescaleExtensionPostHook(fallbackLogger *slog.Logger) PostMigrationHook {
	return func(ctx context.Context, bunDB *bun.DB, componentLogger *slog.Logger) error {
		if bunDB == nil {
			if componentLogger != nil {
				componentLogger.Warn("skipping TimescaleDB verification; Bun database is nil")
			} else if fallbackLogger != nil {
				fallbackLogger.Warn("skipping TimescaleDB verification; Bun database is nil")
			}
			return nil
		}

		logger := componentLogger
		if logger == nil {
			logger = fallbackLogger
		}

		if logger == nil {
			return nil
		}

		ctx = ensureContext(ctx)

		const (
			extensionName   = "timescaledb"
			statusId        = "system.timescaledb.status"
			statusCreatedBy = "system"
		)

		statusCreatedAt := time.Unix(0, 0).UTC()

		var available bool
		if err := bunDB.NewSelect().
			ColumnExpr("COUNT(*) > 0").
			TableExpr("pg_available_extensions").
			Where("name = ?", extensionName).
			Scan(ctx, &available); err != nil {
			logger.Warn("failed to check TimescaleDB availability", "error", err)
		}

		var activationErr error
		if available {
			if err := createTimescaleExtensionLocked(ctx, bunDB.DB); err != nil {
				activationErr = err
				logger.Error("failed to create TimescaleDB extension", "error", err)
			}
		} else {
			activationErr = errors.New("extension not available on server")
			logger.Error("TimescaleDB extension not available on this server; hypertable features unavailable")
		}

		type extensionInfo struct {
			Version sql.NullString `bun:"version"`
			Schema  sql.NullString `bun:"schema"`
		}

		var info extensionInfo
		err := bunDB.NewSelect().
			TableExpr("pg_extension AS e").
			ColumnExpr("e.extversion AS version").
			ColumnExpr("ns.nspname AS schema").
			Join("JOIN pg_namespace AS ns ON ns.oid = e.extnamespace").
			Where("e.extname = ?", extensionName).
			Limit(1).
			Scan(ctx, &info)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			logger.Error("TimescaleDB extension not enabled; hypertable features unavailable")
		case err != nil:
			logger.Error("failed to verify TimescaleDB extension", "error", err)
		}

		var hasCreateHypertable bool
		if err := bunDB.NewSelect().
			ColumnExpr("COUNT(*) > 0").
			TableExpr("pg_proc").
			Where("proname = ?", "create_hypertable").
			Scan(ctx, &hasCreateHypertable); err != nil {
			logger.Warn("unable to confirm presence of create_hypertable function", "error", err)
		}

		hypertableResults := map[string]bool{}

		if hasCreateHypertable {
			tables := []string{memoryNodesTableName, secretMemoryNodesTableName}

			for _, table := range tables {
				// Already one: nothing to convert. The lookup used to read
				// `timescaledb_information.hypertable`, a view that does not
				// exist, so it always fell through to create_hypertable below
				// -- harmless under if_not_exists, and a misleading log line on
				// every boot. An error here still falls through, as it did.
				if isHypertable, _, err := hypertableCompression(ctx, bunDB, table); err == nil && isHypertable {
					hypertableResults[table] = true
					continue
				} else if err != nil {
					logger.Warn("failed to read the hypertable catalog; relying on create_hypertable", "table", table, "error", err)
				}

				// "MemoryNodes" gets no default ("createdAt" DESC) index. Every
				// index is copied to every chunk and planned by every read, and
				// that one serves no read the reviewed indexes do not
				// (memorynodes.UnneededMemoryNodesIndexes). TimescaleDB skips it
				// anyway while a one-column createdAt index exists, which on a
				// new install is the sign-in activity index the lookup job
				// drops; asking for none keeps the result from resting on that.
				defaults := ""
				if table == memoryNodesTableName {
					defaults = ", create_default_indexes => FALSE"
				}
				query := fmt.Sprintf("SELECT create_hypertable('%s'::regclass, 'createdAt', migrate_data => TRUE, if_not_exists => TRUE%s)", quoteIdentifier(table), defaults)
				if _, err := bunDB.ExecContext(ctx, query); err != nil {
					if isUndefinedRelationError(err) {
						logger.Warn("failed to ensure hypertable; table missing (run migrations?)", "table", table, "error", err)
					} else {
						logger.Warn("failed to ensure hypertable", "table", table, "error", err)
					}
					hypertableResults[table] = false
				} else {
					hypertableResults[table] = true
				}
			}
		}

		// The compression 20260609 intended and no install ever got, applied
		// where the conversion above happens (memory_nodes_compression.go,
		// memql#5421). Self-guarding: it acts only on a hypertable with no
		// compression settings and no DELETE trigger carrying a transition
		// table, records what it decided, and never fails the boot.
		compression := map[string]string{
			memoryNodesTableName: ensureMemoryNodesCompression(ctx, bunDB, logger),
		}

		// Four-week chunks instead of TimescaleDB's weekly default, applied
		// here for the reason compression is: a fresh install's table becomes
		// a hypertable only in this hook (memory_nodes_chunk_interval.go).
		// Self-guarding as well: it replaces only the default, leaves an
		// operator's own interval alone, and never fails the boot.
		chunkIntervals := map[string]string{
			memoryNodesTableName: ensureMemoryNodesChunkInterval(ctx, bunDB, logger),
		}

		installed := info.Version.Valid
		version := ""

		if installed {
			version = info.Version.String
		}

		schema := ""
		if info.Schema.Valid {
			schema = info.Schema.String
		}

		payload := map[string]any{
			"installed":           installed,
			"version":             version,
			"schema":              schema,
			"hasCreateHypertable": hasCreateHypertable,
			"available":           available,
			"checked_at":          time.Now().UTC().Format(time.RFC3339Nano),
		}

		if activationErr != nil {
			payload["activation_error"] = activationErr.Error()
		}

		if len(hypertableResults) > 0 {
			payload["hypertables"] = hypertableResults
		}

		payload["compression"] = compression
		payload["chunkInterval"] = chunkIntervals

		payloadJSON, payloadErr := json.Marshal(payload)

		if payloadErr != nil {
			logger.Warn("failed to marshal TimescaleDB status payload", "error", payloadErr)
		}

		schemaJSON, schemaErr := json.Marshal(map[string]any{
			"type":   "timescaledb_extension_status",
			"source": "runtime",
		})

		if schemaErr != nil {
			logger.Warn("failed to marshal TimescaleDB status schema", "error", schemaErr)
		}

		if payloadErr == nil && schemaErr == nil {
			type statusRecord struct {
				bun.BaseModel `bun:"table:MemoryNodes"`
				ID            string          `bun:",pk"`
				CreatedAt     time.Time       `bun:"\"createdAt\",pk"`
				CreatedBy     string          `bun:"\"createdBy\",notnull"`
				Concept       string          `bun:",notnull"`
				Schema        json.RawMessage `bun:"type:JSONB,notnull"`
				Payload       json.RawMessage `bun:"type:JSONB,notnull"`
			}

			node := &statusRecord{
				ID:        statusId,
				CreatedAt: statusCreatedAt,
				CreatedBy: statusCreatedBy,
				Concept:   "system.migration",
				Schema:    schemaJSON,
				Payload:   payloadJSON,
			}

			if _, err := bunDB.NewInsert().
				Model(node).
				On(`CONFLICT (id, "createdAt") DO UPDATE`).
				Set("schema = EXCLUDED.schema, payload = EXCLUDED.payload").
				Exec(ctx); err != nil {
				logger.Warn("failed to upsert TimescaleDB status node", "error", err)
			}
		}

		if installed {
			logger.Info(
				"timescaledb extension enabled",
				"version", version,
				"schema", schema,
				"hasCreateHypertable", hasCreateHypertable,
				"hypertables", hypertableResults,
				"compression", compression,
				"chunkInterval", chunkIntervals,
			)
		} else if activationErr == nil {
			logger.Error("TimescaleDB extension not enabled after attempted activation")
		}
		return nil
	}
}

func quoteIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func isUndefinedRelationError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "42P01")
}

func timescaleExtensionInitHook(fallbackLogger *slog.Logger) InitHook {
	return func(ctx context.Context, sqlDB *sql.DB) error {
		if sqlDB == nil {
			return nil
		}

		logger := fallbackLogger
		ctx = ensureContext(ctx)

		if _, err := sqlDB.ExecContext(ctx, "SELECT 1"); err != nil {
			logger.Warn("TimescaleDB availability check failed", "error", err)
			return nil
		}

		if err := createTimescaleExtensionLocked(ctx, sqlDB); err != nil {
			logger.Error("failed to create TimescaleDB extension during init", "error", err)
		}

		return nil
	}
}

// timescaleExtensionAdvisoryLockKey is an arbitrary fixed 64-bit key shared by
// every pod's extension-create path so they all contend on the same lock. The
// value is the ASCII bytes "tmsldbex" — only its stability across pods matters.
const timescaleExtensionAdvisoryLockKey int64 = 0x746d736c64626578

// createTimescaleExtensionLocked runs `CREATE EXTENSION IF NOT EXISTS
// timescaledb` while holding a transaction-scoped Postgres advisory lock, so
// that pods booting simultaneously during a rollout serialize on the catalog
// write instead of racing into `tuple concurrently updated` (XX000) (#1099).
//
// The lock is transaction-scoped (`pg_advisory_xact_lock`) rather than
// session-scoped on purpose: it is bound to this transaction's single
// connection and auto-releases at COMMIT/ROLLBACK. A session-level lock would
// break here because the surrounding hooks issue their statements through a
// connection pool, so a separate `pg_advisory_unlock` could land on a
// different connection than the one that acquired the lock.
func createTimescaleExtensionLocked(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return nil
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op once Commit succeeds; best-effort on the error path

	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1)", timescaleExtensionAdvisoryLockKey); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, "CREATE EXTENSION IF NOT EXISTS timescaledb"); err != nil {
		return err
	}

	return tx.Commit()
}

func (db *TimescaleDBDatabase) Migrator() (*migrate.Migrator, error) {
	if db == nil {
		return nil, fmt.Errorf("timescaledb database is nil")
	}

	if db.PostgresDatabase == nil || db.Database == nil {
		return nil, fmt.Errorf("database is not initialized")
	}

	db.Database.Lock()
	bunDB := db.Database.Bun
	cfg := db.Database.config
	migrations := db.Database.config.migrations
	db.Database.Unlock()

	if bunDB == nil {
		return nil, fmt.Errorf("bun database is not initialized")
	}

	if cfg == nil {
		return nil, fmt.Errorf("database configuration is not initialized")
	}

	if migrations == nil {
		return nil, fmt.Errorf("no migrations registered")
	}

	return migrate.NewMigrator(bunDB, migrations, migrate.WithMarkAppliedOnSuccess(true)), nil
}
