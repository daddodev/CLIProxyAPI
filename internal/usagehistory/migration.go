package usagehistory

import (
	"database/sql"
	"fmt"
)

func prepareSchema(db *sql.DB) error {
	tx, errBegin := db.Begin()
	if errBegin != nil {
		return errBegin
	}
	defer func() { _ = tx.Rollback() }()
	if _, errSchema := tx.Exec(schema); errSchema != nil {
		return errSchema
	}
	for _, table := range []string{"usage_minute", "usage_hour"} {
		if errMigrate := addCacheWriteSplit(tx, table); errMigrate != nil {
			return fmt.Errorf("migrate %s: %w", table, errMigrate)
		}
		if errMigrate := migrateProjectColumn(tx, table); errMigrate != nil {
			return fmt.Errorf("migrate %s: %w", table, errMigrate)
		}
	}
	return tx.Commit()
}

// addCacheWriteSplit adds the cache write lifetimes. Existing rows keep zero in
// both, which marks their lifetime as unknown. The columns have defaults, so an
// older binary can still open and write the database after a rollback.
func addCacheWriteSplit(tx *sql.Tx, table string) error {
	for _, column := range []string{"cache_write_5m", "cache_write_1h"} {
		var exists bool
		if errCheck := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM pragma_table_info(?) WHERE name = ?)`, table, column).Scan(&exists); errCheck != nil {
			return errCheck
		}
		if exists {
			continue
		}
		if _, errAdd := tx.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column + ` INTEGER NOT NULL DEFAULT 0 CHECK (` + column + ` >= 0)`); errAdd != nil {
			return errAdd
		}
	}
	return nil
}

// SQLite cannot add a column to a primary key in place. Rebuild both rollups
// in one transaction, leaving legacy rows in the unassigned project group.
func migrateProjectColumn(tx *sql.Tx, table string) error {
	var hasProject bool
	if errCheck := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM pragma_table_info(?) WHERE name = 'project')`, table).Scan(&hasProject); errCheck != nil || hasProject {
		return errCheck
	}
	columns := "bucket, provider, model, auth_index, tier, " + counterColumns
	for _, statement := range []string{
		`CREATE TABLE ` + table + `_with_project` + rollupSchema,
		`INSERT INTO ` + table + `_with_project (` + columns + `) SELECT ` + columns + ` FROM ` + table,
		`DROP TABLE ` + table,
		`ALTER TABLE ` + table + `_with_project RENAME TO ` + table,
	} {
		if _, errExec := tx.Exec(statement); errExec != nil {
			return errExec
		}
	}
	return nil
}
