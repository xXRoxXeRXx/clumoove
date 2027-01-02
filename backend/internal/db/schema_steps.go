package db

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"

	"github.com/lib/pq"
)

// InitDB runs on every start, next to processes that already use the database.
// ALTER TABLE, CREATE INDEX and CREATE or DROP TRIGGER lock their table even if
// IF [NOT] EXISTS then leaves nothing to do. A start that waits for such a lock
// while it holds another one can deadlock with a running transaction. The steps
// in this file therefore look into the catalog first, which takes no table lock,
// and run every statement in a transaction of its own. An interrupted upgrade
// continues with the next start.
//
// A foreign key is the exception to one table per transaction: PostgreSQL also
// locks the referenced table when the key is created or dropped, alone or as part
// of a CREATE TABLE or ADD COLUMN. A new table still gets all its keys at once, so
// that it never exists without them. This happens only once per database.

var (
	addColumnTable = regexp.MustCompile(`^\s*ALTER TABLE (\w+) ADD COLUMN IF NOT EXISTS `)
	addColumnName  = regexp.MustCompile(`ADD COLUMN IF NOT EXISTS (\w+)`)
	createIndex    = regexp.MustCompile(`^\s*CREATE (?:UNIQUE )?INDEX IF NOT EXISTS (\w+) ON `)
)

// execIfMissing runs each statement unless everything it adds exists. It accepts
// ALTER TABLE ... ADD COLUMN IF NOT EXISTS and CREATE INDEX IF NOT EXISTS.
func execIfMissing(database *sql.DB, statements ...string) error {
	for _, statement := range statements {
		if strings.Contains(statement, ";") {
			return fmt.Errorf("schema step must be a single statement: %s", statement)
		}
		var exists bool
		var err error
		if table := addColumnTable.FindStringSubmatch(statement); table != nil {
			var columns []string
			for _, match := range addColumnName.FindAllStringSubmatch(statement, -1) {
				columns = append(columns, match[1])
			}
			err = database.QueryRow(`SELECT COUNT(*) = $3 FROM pg_attribute WHERE attrelid = to_regclass($1) AND attname = ANY($2) AND NOT attisdropped`,
				table[1], pq.Array(columns), len(columns)).Scan(&exists)
		} else if index := createIndex.FindStringSubmatch(statement); index != nil {
			err = database.QueryRow(`SELECT to_regclass($1) IS NOT NULL`, index[1]).Scan(&exists)
		} else {
			return fmt.Errorf("schema step adds neither columns nor an index: %s", statement)
		}
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		if _, err := database.Exec(statement); err != nil {
			return err
		}
	}
	return nil
}

// replaceConstraint gives the table the constraint unless it has one of that name
// whose definition contains current. current is a part, as PostgreSQL prints it,
// that older definitions lack; change it together with the definition. Constraints
// under the superseded names go in the same statement, so that the table is never
// without the rule.
func replaceConstraint(database *sql.DB, table, name, current, definition string, superseded ...string) error {
	var upToDate bool
	if err := database.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = to_regclass($1) AND conname = $2 AND strpos(pg_get_constraintdef(oid), $3) > 0)
		AND NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = to_regclass($1) AND conname = ANY($4))`,
		table, name, current, pq.Array(superseded)).Scan(&upToDate); err != nil {
		return err
	}
	if upToDate {
		return nil
	}
	changes := ""
	for _, old := range append([]string{name}, superseded...) {
		changes += `DROP CONSTRAINT IF EXISTS ` + old + `, `
	}
	_, err := database.Exec(`ALTER TABLE ` + table + ` ` + changes + `ADD CONSTRAINT ` + name + ` ` + definition)
	return err
}

// dropConstraints removes those of the named constraints that the table has.
func dropConstraints(database *sql.DB, table string, names ...string) error {
	var changes sql.NullString
	if err := database.QueryRow(`SELECT string_agg(format('DROP CONSTRAINT %I', conname), ', ') FROM pg_constraint WHERE conrelid = to_regclass($1) AND conname = ANY($2)`,
		table, pq.Array(names)).Scan(&changes); err != nil || !changes.Valid {
		return err
	}
	_, err := database.Exec(`ALTER TABLE ` + table + ` ` + changes.String)
	return err
}

// replaceIndex replaces an index unless its current definition already contains
// current. When up to date it takes no table lock.
func replaceIndex(database *sql.DB, name, current, createStatement string) error {
	var upToDate bool
	if err := database.QueryRow(`SELECT to_regclass($1) IS NOT NULL AND strpos(pg_get_indexdef(to_regclass($1)), $2) > 0`,
		name, current).Scan(&upToDate); err != nil {
		return err
	}
	if upToDate {
		return nil
	}
	tx, err := database.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DROP INDEX IF EXISTS ` + name); err != nil {
		return err
	}
	if _, err := tx.Exec(createStatement); err != nil {
		return err
	}
	return tx.Commit()
}

// setEmptyDefaults gives the text columns the default ” if they have none.
func setEmptyDefaults(database *sql.DB, table string, columns ...string) error {
	var changes sql.NullString
	if err := database.QueryRow(`SELECT string_agg(format('ALTER COLUMN %I SET DEFAULT ''''', attname), ', ') FROM pg_attribute WHERE attrelid = to_regclass($1) AND attname = ANY($2) AND NOT atthasdef`,
		table, pq.Array(columns)).Scan(&changes); err != nil || !changes.Valid {
		return err
	}
	_, err := database.Exec(`ALTER TABLE ` + table + ` ` + changes.String)
	return err
}

// createTrigger runs the statement unless the table has a trigger of that name.
func createTrigger(database *sql.DB, table, name, statement string) error {
	var exists bool
	if err := database.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = to_regclass($1) AND tgname = $2)`, table, name).Scan(&exists); err != nil || exists {
		return err
	}
	_, err := database.Exec(statement)
	return err
}

// createUpdatedAtTriggers creates the trigger update_<table>_updated_at.
func createUpdatedAtTriggers(database *sql.DB, tables ...string) error {
	for _, table := range tables {
		name := "update_" + table + "_updated_at"
		if err := createTrigger(database, table, name, `CREATE TRIGGER `+name+` BEFORE UPDATE ON `+table+` FOR EACH ROW EXECUTE FUNCTION update_updated_at_column()`); err != nil {
			return fmt.Errorf("%s: %w", table, err)
		}
	}
	return nil
}
