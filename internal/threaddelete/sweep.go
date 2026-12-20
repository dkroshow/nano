// Package threaddelete removes one thread's rows from Nano's SQLite stores
// and keeps the plain record of each permanent deletion. It decides which
// rows belong to a thread from the store's own schema, so a table added later
// is covered without a change here.
package threaddelete

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Target names one conversation by every id Nano knows it under.
type Target struct {
	HostedIDs  []string `json:"hostedThreadIds"`
	NativeIDs  []string `json:"nativeThreadIds"`
	CatalogIDs []string `json:"catalogThreadIds"`
}

func (t Target) ids() []any {
	seen := map[string]bool{}
	var ids []any
	for _, group := range [][]string{t.HostedIDs, t.NativeIDs, t.CatalogIDs} {
		for _, id := range group {
			if id != "" && !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// Empty reports whether the target names nothing.
func (t Target) Empty() bool { return len(t.ids()) == 0 }

// ownerColumns name the thread a row belongs to. A row whose column holds one
// of the target's ids is the thread's own row. Columns that only mention a
// thread (who sent a prompt or mail, who launched a child) are not listed:
// those rows belong to another thread and stay.
var ownerColumns = []string{"hosted_thread_id", "target_hosted_thread_id", "recipient_hosted_id", "native_thread_id", "thread_id"}

// Link ties a child table to its parent where the schema declares no
// cascading foreign key: the child row goes when its parent row goes.
type Link struct{ Table, Column, Parent, ParentColumn string }

// Store is one SQLite store that may hold rows of a deleted thread. DB is the
// store's own single-connection handle, so the deletion is serialized with the
// store's other writes.
type Store struct {
	Name  string
	DB    *sql.DB
	Links []Link
}

type storeTable struct {
	name     string
	owners   []string
	parents  []Link
	children []string
}

// schema reads which tables hold thread rows and how they hang together.
func (s Store) schema(ctx context.Context) (map[string]*storeTable, error) {
	names, err := queryStrings(ctx, s.DB, `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	tables := map[string]*storeTable{}
	for _, name := range names {
		columns, err := queryStrings(ctx, s.DB, `SELECT name FROM pragma_table_info(?)`, name)
		if err != nil {
			return nil, err
		}
		table := &storeTable{name: name}
		for _, owner := range ownerColumns {
			for _, column := range columns {
				if column == owner {
					table.owners = append(table.owners, owner)
				}
			}
		}
		tables[name] = table
	}
	for _, name := range names {
		rows, err := s.DB.QueryContext(ctx, `SELECT id, "table", "from", "to", on_delete FROM pragma_foreign_key_list(?)`, name)
		if err != nil {
			return nil, err
		}
		keys := map[int]int{}
		var links []Link
		var cascades []bool
		for rows.Next() {
			var id int
			var parent, from, onDelete string
			var to sql.NullString
			if err := rows.Scan(&id, &parent, &from, &to, &onDelete); err != nil {
				rows.Close()
				return nil, err
			}
			keys[id]++
			links = append(links, Link{Table: name, Column: from, Parent: parent, ParentColumn: to.String})
			cascades = append(cascades, strings.EqualFold(onDelete, "CASCADE"))
			if keys[id] > 1 || !to.Valid {
				rows.Close()
				return nil, fmt.Errorf("%s store: table %s has a foreign key shape the thread deletion cannot follow", s.Name, name)
			}
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		for index, link := range links {
			if tables[link.Parent] == nil || link.Parent == name {
				continue
			}
			tables[link.Parent].children = append(tables[link.Parent].children, name)
			if cascades[index] {
				tables[name].parents = append(tables[name].parents, link)
			}
		}
	}
	for _, link := range s.Links {
		if tables[link.Table] == nil || tables[link.Parent] == nil {
			continue
		}
		tables[link.Table].parents = append(tables[link.Table].parents, link)
		tables[link.Parent].children = append(tables[link.Parent].children, link.Table)
	}
	return tables, nil
}

// condition is the WHERE clause that selects the target's rows in one table,
// or "" when the table holds none. It reads the ids from the doomed CTE.
func condition(tables map[string]*storeTable, name string, path map[string]bool) string {
	table := tables[name]
	var parts []string
	for _, owner := range table.owners {
		parts = append(parts, quote(owner)+` IN (SELECT id FROM doomed)`)
	}
	path[name] = true
	for _, link := range table.parents {
		if path[link.Parent] {
			continue
		}
		if parent := condition(tables, link.Parent, path); parent != "" {
			parts = append(parts, quote(link.Column)+` IN (SELECT `+quote(link.ParentColumn)+` FROM `+quote(link.Parent)+` WHERE `+parent+`)`)
		}
	}
	delete(path, name)
	return strings.Join(parts, " OR ")
}

// deletionOrder lists the tables that hold target rows, each after every
// table that refers to it.
func deletionOrder(tables map[string]*storeTable) []string {
	names := make([]string, 0, len(tables))
	for name := range tables {
		names = append(names, name)
	}
	sort.Strings(names)
	var order []string
	done := map[string]bool{}
	var visit func(string)
	visit = func(name string) {
		if done[name] {
			return
		}
		done[name] = true
		for _, child := range tables[name].children {
			visit(child)
		}
		if condition(tables, name, map[string]bool{}) != "" {
			order = append(order, name)
		}
	}
	for _, name := range names {
		visit(name)
	}
	return order
}

func withDoomed(ids []any) string {
	return `WITH doomed(id) AS (VALUES ` + strings.TrimSuffix(strings.Repeat("(?),", len(ids)), ",") + `) `
}

// Count reports, per table, the rows of this store that belong to the target.
// A table with none is left out.
func (s Store) Count(ctx context.Context, target Target) (map[string]int64, error) {
	counts := map[string]int64{}
	ids := target.ids()
	if len(ids) == 0 {
		return counts, nil
	}
	tables, err := s.schema(ctx)
	if err != nil {
		return nil, err
	}
	for _, name := range deletionOrder(tables) {
		var rows int64
		query := withDoomed(ids) + `SELECT COUNT(*) FROM ` + quote(name) + ` WHERE ` + condition(tables, name, map[string]bool{})
		if err := s.DB.QueryRowContext(ctx, query, ids...).Scan(&rows); err != nil {
			return nil, fmt.Errorf("%s store: count %s: %w", s.Name, name, err)
		}
		if rows > 0 {
			counts[name] = rows
		}
	}
	return counts, nil
}

// Delete removes the target's rows and overwrites the bytes they occupied:
// secure_delete is on for the whole call, and the write-ahead log, which keeps
// old page images, is reset at the end. cleanup, when set, runs first with
// secure_delete already on; a store that also keeps these rows in memory drops
// them there through its own interface. removed counts the rows that were
// present before the call and are gone after it.
func (s Store) Delete(ctx context.Context, target Target, cleanup func() error) (removed map[string]int64, walReset bool, err error) {
	ids := target.ids()
	if len(ids) == 0 {
		return map[string]int64{}, true, nil
	}
	// The pragma below is set on a connection, so it holds for the store's
	// writes only when the store has exactly one.
	if s.DB.Stats().MaxOpenConnections != 1 {
		return nil, false, fmt.Errorf("%s store: secure deletion needs a single-connection store", s.Name)
	}
	before, err := s.Count(ctx, target)
	if err != nil {
		return nil, false, err
	}
	if err := s.secureDelete(ctx, "ON"); err != nil {
		return nil, false, err
	}
	defer func() {
		if offErr := s.secureDelete(context.WithoutCancel(ctx), "OFF"); err == nil {
			err = offErr
		}
	}()
	if cleanup != nil {
		if err := cleanup(); err != nil {
			return nil, false, fmt.Errorf("%s store: %w", s.Name, err)
		}
	}
	tables, err := s.schema(ctx)
	if err != nil {
		return nil, false, err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	for _, name := range deletionOrder(tables) {
		query := withDoomed(ids) + `DELETE FROM ` + quote(name) + ` WHERE ` + condition(tables, name, map[string]bool{})
		if _, err := tx.ExecContext(ctx, query, ids...); err != nil {
			return nil, false, fmt.Errorf("%s store: delete %s: %w", s.Name, name, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	// A replaced connection would have dropped the pragma without an error.
	var on int
	if err := s.DB.QueryRowContext(ctx, `PRAGMA secure_delete`).Scan(&on); err != nil {
		return nil, false, err
	}
	if on != 1 {
		return nil, false, fmt.Errorf("%s store: secure_delete did not stay on; the deleted rows may not be overwritten", s.Name)
	}
	after, err := s.Count(ctx, target)
	if err != nil {
		return nil, false, err
	}
	if len(after) != 0 {
		return nil, false, fmt.Errorf("%s store: rows of the deleted thread remain", s.Name)
	}
	var busy, logFrames, checkpointed int
	if err := s.DB.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpointed); err != nil {
		return nil, false, fmt.Errorf("%s store: reset write-ahead log: %w", s.Name, err)
	}
	return before, busy == 0, nil
}

func (s Store) secureDelete(ctx context.Context, value string) error {
	var on int
	if err := s.DB.QueryRowContext(ctx, `PRAGMA secure_delete=`+value).Scan(&on); err != nil {
		return fmt.Errorf("%s store: set secure_delete: %w", s.Name, err)
	}
	if (value == "ON") != (on == 1) {
		return errors.New(s.Name + " store: secure_delete did not change")
	}
	return nil
}

func quote(identifier string) string {
	return `"` + strings.ReplaceAll(identifier, `"`, `""`) + `"`
}

func queryStrings(ctx context.Context, db *sql.DB, query string, args ...any) ([]string, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}
