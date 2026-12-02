package nodeupgrade

import (
	"strconv"
	"strings"
)

// Realtime keeps one row per Postgres Changes subscription in each project's database
// (realtime.subscription) and writes it with an upsert whose ON CONFLICT clause names a unique
// index. Tenant migration 20261027120000_hash_subscription_filters_index replaced that index
// (subscription_id, entity, filters, action_filter, coalesce(selected_columns, '{}')) with one on
// realtime.filters_hash(filters), and the releases from v2.148.5 on write the upsert against the
// new one. Migrations only go forward, so a Realtime older than v2.148.5 that serves a project
// whose tenant already ran the migration finds no unique index that matches its ON CONFLICT
// clause: every Postgres Changes subscribe fails. Broadcast and Presence use no such upsert and
// are unaffected. Supavise does not run the migration's down step on a rollback: the tenant
// recorded it as applied, so the older release would not run it again, and rebuilding the old
// index can drop subscriptions whose filters outgrew it (realtime v2.181.0, the migration's down).
// A rollback across the boundary is allowed and says so, with the statements that restore the
// index; the pre-upgrade backup is the other way back.
const realtimeFiltersHashFrom = "2.148.5"

// realtimeVersion extracts "2.148.5" from a pin such as "realtime-v2.148.5-r0".
func realtimeVersion(tag string) string {
	v := strings.TrimPrefix(tag, "realtime-")
	v = strings.TrimPrefix(v, "v")
	if i := strings.Index(v, "-"); i >= 0 {
		v = v[:i]
	}
	return v
}

// semverLess reports whether dotted number a is older than b; a part that is not a number is 0.
func semverLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(pb[i])
		}
		if x != y {
			return x < y
		}
	}
	return false
}

// RealtimeBeforeFiltersHash reports whether the Realtime pin tag is older than the first release
// that writes subscriptions against the hashed index. An unreadable tag is not older.
func RealtimeBeforeFiltersHash(tag string) bool {
	v := realtimeVersion(tag)
	return v != "" && v[0] >= '0' && v[0] <= '9' && semverLess(v, realtimeFiltersHashFrom)
}

// RealtimeRollbackNote is the warning for a move of Realtime from one pin to another that crosses
// the index swap in the older direction, or "" when it does not.
func RealtimeRollbackNote(from, to string) string {
	if RealtimeBeforeFiltersHash(from) || !RealtimeBeforeFiltersHash(to) {
		return ""
	}
	return "Realtime " + realtimeVersion(to) + " is older than v" + realtimeFiltersHashFrom + ", which wrote subscriptions against a different unique index. " +
		"The projects' databases keep the new index, so on the older Realtime every Postgres Changes subscribe fails (Broadcast and Presence still work). " +
		"Going back to the old index in a project's database takes: " + RealtimeRestoreIndexSQL
}

// RealtimeRestoreIndexSQL is the down step of the tenant migration, run as supabase_admin in a
// project's postgres database. It deletes the subscriptions whose filters are too long to index
// by value; clients create them again when they reconnect.
const RealtimeRestoreIndexSQL = "DROP INDEX IF EXISTS realtime.subscription_subscription_id_entity_filters_hash_key; " +
	"DELETE FROM realtime.subscription WHERE pg_catalog.octet_length(filters::text) > 2704; " +
	"CREATE UNIQUE INDEX IF NOT EXISTS subscription_subscription_id_entity_filters_action_filter_selected_columns_key ON realtime.subscription (subscription_id, entity, filters, action_filter, coalesce(selected_columns, '{}'))."

// RealtimeUpgradeNote is the note for a move that crosses the swap going forward.
func RealtimeUpgradeNote(from, to string) string {
	if from == "" || !RealtimeBeforeFiltersHash(from) || RealtimeBeforeFiltersHash(to) {
		return ""
	}
	return "Realtime's tenant migrations only go forward. Realtime " + realtimeVersion(to) + " replaces the unique index of realtime.subscription in every project's database, and a Realtime older than v" + realtimeFiltersHashFrom + " cannot subscribe to Postgres Changes on the new index. A rollback onto such a release prints the statements that restore the old one."
}
