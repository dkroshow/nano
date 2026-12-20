package threaddelete

import (
	"context"
	"database/sql"
	"fmt"
)

// maxHostedRecords stops a deletion whose id resolves to an implausible
// number of hosted records: one conversation has one, or a few after it was
// adopted again.
const maxHostedRecords = 8

// HostedIdentity is what the hosted-thread store knows about one
// conversation: every hosted record of it, every native id those records have
// held, and the keys its Claude shim spool files are named by.
type HostedIdentity struct {
	HostedIDs []string
	NativeIDs []string
	SpoolKeys []string
}

// ResolveHosted follows hosted record to native id and back until nothing new
// appears. refs are exact hosted or native ids.
func ResolveHosted(ctx context.Context, db *sql.DB, refs []string) (HostedIdentity, error) {
	hosted, native := map[string]bool{}, map[string]bool{}
	var identity HostedIdentity
	pending := append([]string(nil), refs...)
	add := func(seen map[string]bool, list *[]string, id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			*list = append(*list, id)
			pending = append(pending, id)
		}
	}
	for len(pending) > 0 {
		ref := pending[0]
		pending = pending[1:]
		if ref == "" {
			continue
		}
		rows, err := db.QueryContext(ctx, `
SELECT hosted_thread_id, native_thread_id FROM hosted_thread_native_ids WHERE hosted_thread_id = ?1 OR native_thread_id = ?1
UNION SELECT hosted_thread_id, current_native_id FROM hosted_threads WHERE hosted_thread_id = ?1 OR current_native_id = ?1
UNION SELECT hosted_thread_id, native_thread_id FROM hosted_attachments WHERE hosted_thread_id = ?1 OR native_thread_id = ?1`, ref)
		if err != nil {
			return HostedIdentity{}, fmt.Errorf("resolve hosted thread identity: %w", err)
		}
		for rows.Next() {
			var hostedID, nativeID sql.NullString
			if err := rows.Scan(&hostedID, &nativeID); err != nil {
				rows.Close()
				return HostedIdentity{}, err
			}
			add(hosted, &identity.HostedIDs, hostedID.String)
			add(native, &identity.NativeIDs, nativeID.String)
		}
		if err := rows.Close(); err != nil {
			return HostedIdentity{}, err
		}
		if len(identity.HostedIDs) > maxHostedRecords {
			return HostedIdentity{}, fmt.Errorf("this id resolves to more than %d hosted threads; refusing to treat them as one conversation", maxHostedRecords)
		}
	}
	spool := map[string]bool{}
	for _, hostedID := range identity.HostedIDs {
		keys, err := queryStrings(ctx, db, `SELECT shim_session_id FROM hosted_attachments WHERE hosted_thread_id = ? AND shim_session_id IS NOT NULL`, hostedID)
		if err != nil {
			return HostedIdentity{}, fmt.Errorf("resolve shim sessions: %w", err)
		}
		for _, key := range append([]string{hostedID}, keys...) {
			if key != "" && !spool[key] {
				spool[key] = true
				identity.SpoolKeys = append(identity.SpoolKeys, key)
			}
		}
	}
	return identity, nil
}
